// Command cpctl is the workflow-side client for the control plane.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

const usage = `usage:
  cpctl actions
  cpctl run [-p key=value]... [-ref REF] [-input-job ID] [-no-wait] ACTION
  cpctl status JOB_ID
  cpctl logs JOB_ID
  cpctl result JOB_ID NAME [-o PATH]   a file the job declared as a result, to PATH or stdout
  cpctl cancel JOB_ID
  cpctl dev-token key=value...   token for a server started with -insecure-dev-auth
  cpctl version

environment:
  CONTROLPLANE_URL        server base URL (required)
  CONTROLPLANE_AUDIENCE   OIDC audience to request from GitHub
  CONTROLPLANE_TOKEN      bearer token to use instead of GitHub OIDC (local testing)
`

// Set by release builds with -ldflags "-X main.version=X.Y.Z".
var version = "dev"

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	if cmd == "version" {
		fmt.Println(version)
		return
	}
	if cmd == "dev-token" {
		devToken(args)
		return
	}
	apiClient, err := newClient()
	if err != nil {
		fatal(err)
	}
	switch cmd {
	case "actions":
		err = apiClient.printJSON("GET", "/v1/actions", nil)
	case "run":
		var code int
		code, err = apiClient.run(args)
		if err == nil {
			os.Exit(code)
		}
	case "status":
		err = apiClient.printJSON("GET", "/v1/jobs/"+arg(args), nil)
	case "logs":
		_, err = apiClient.stream(context.Background(), arg(args))
	case "result":
		err = apiClient.result(args)
	case "cancel":
		err = apiClient.printJSON("POST", "/v1/jobs/"+arg(args)+"/cancel", nil)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fatal(err)
	}
}

func arg(args []string) string {
	if len(args) != 1 {
		fatal(errors.New("expected exactly one JOB_ID"))
	}
	return url.PathEscape(args[0])
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "cpctl:", err)
	os.Exit(1)
}

const (
	// Age at which a cached OIDC token is refreshed, well before GitHub's expiry.
	tokenRefreshAfter = time.Minute
	// A cached token is still sent until this long before its exp, covering clock skew and request time.
	tokenExpiryMargin = 30 * time.Second
	// Backoff between attempts after a transient failure, doubling up to the max.
	retryInitial = time.Second
	retryMax     = 16 * time.Second
	// Attempts per request; 1+2+4+8+16 s of backoff rides out a short outage.
	retryAttempts = 6
)

type client struct {
	base, audience, static string
	http                   *http.Client

	mu         sync.Mutex
	token      string
	fetched    time.Time
	expires    time.Time
	retryAt    time.Time
	retryDelay time.Duration
}

// statusError is an HTTP error answer from the OIDC token endpoint or the control plane.
type statusError struct {
	code int
	msg  string
}

func (err statusError) Error() string { return err.msg }

func newClient() (*client, error) {
	base := strings.TrimSuffix(os.Getenv("CONTROLPLANE_URL"), "/")
	if base == "" {
		return nil, errors.New("CONTROLPLANE_URL is not set")
	}
	return &client{
		base:     base,
		audience: os.Getenv("CONTROLPLANE_AUDIENCE"),
		static:   os.Getenv("CONTROLPLANE_TOKEN"),
		http:     &http.Client{Timeout: 3 * time.Minute},
	}, nil
}

// bearer returns a GitHub OIDC token, refreshed every minute since they are short lived.
// While the token endpoint fails transiently, the cached token is used until its exp and
// refreshes are retried with backoff; without a usable token, bearer waits out the backoff.
func (apiClient *client) bearer(ctx context.Context) (string, error) {
	if apiClient.static != "" {
		return apiClient.static, nil
	}
	apiClient.mu.Lock()
	defer apiClient.mu.Unlock()
	if apiClient.token != "" && time.Since(apiClient.fetched) < tokenRefreshAfter {
		return apiClient.token, nil
	}
	if apiClient.cachedValid() && time.Now().Before(apiClient.retryAt) {
		return apiClient.token, nil
	}
	for attempt := 1; ; attempt++ {
		token, expires, err := fetchOIDCToken(ctx, apiClient.http, apiClient.audience)
		if err == nil {
			apiClient.token, apiClient.fetched, apiClient.expires = token, time.Now(), expires
			apiClient.retryAt, apiClient.retryDelay = time.Time{}, 0
			return token, nil
		}
		if !transient(err) {
			return "", err
		}
		apiClient.retryDelay = nextDelay(apiClient.retryDelay)
		apiClient.retryAt = time.Now().Add(apiClient.retryDelay)
		if apiClient.cachedValid() {
			fmt.Fprintf(os.Stderr, "cpctl: %v; keeping the current token, retrying in %s\n", err, apiClient.retryDelay)
			return apiClient.token, nil
		}
		if attempt == retryAttempts {
			return "", err
		}
		fmt.Fprintf(os.Stderr, "cpctl: %v; retrying in %s\n", err, apiClient.retryDelay)
		if err := sleep(ctx, apiClient.retryDelay); err != nil {
			return "", err
		}
	}
}

func (apiClient *client) cachedValid() bool {
	return apiClient.token != "" && time.Now().Before(apiClient.expires.Add(-tokenExpiryMargin))
}

func fetchOIDCToken(ctx context.Context, httpClient *http.Client, audience string) (string, time.Time, error) {
	reqURL, reqTok := os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL"), os.Getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
	if reqURL == "" || reqTok == "" {
		return "", time.Time{}, errors.New("no OIDC token available: add `permissions: id-token: write` to the workflow, or set CONTROLPLANE_TOKEN")
	}
	if audience != "" {
		reqURL += "&audience=" + url.QueryEscape(audience)
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", reqURL, nil)
	req.Header.Set("Authorization", "Bearer "+reqTok)
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("fetch OIDC token: %w", err)
	}
	defer resp.Body.Close()
	var body struct{ Value string }
	if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&body) != nil || body.Value == "" {
		return "", time.Time{}, statusError{resp.StatusCode, fmt.Sprintf("fetch OIDC token: HTTP %d", resp.StatusCode)}
	}
	expires := tokenExpiry(body.Value)
	return body.Value, expires, nil
}

// transient reports whether a failure is worth retrying: network errors, 429 and 5xx.
func transient(err error) bool {
	var status statusError
	if errors.As(err, &status) {
		return status.code == http.StatusTooManyRequests || status.code >= 500
	}
	var urlErr *url.Error
	return errors.As(err, &urlErr)
}

func nextDelay(delay time.Duration) time.Duration {
	return min(max(2*delay, retryInitial), retryMax)
}

func sleep(ctx context.Context, delay time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(delay):
		return nil
	}
}

// tokenExpiry reads the exp claim without verifying the JWT; the zero time means unknown,
// so the token is never used past its refresh age.
func tokenExpiry(token string) time.Time {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}
	}
	var claims struct{ Exp int64 }
	if json.Unmarshal(payload, &claims) != nil || claims.Exp == 0 {
		return time.Time{}
	}
	return time.Unix(claims.Exp, 0)
}

// do sends a request, retrying transient failures with backoff when repeating it is safe:
// a repeated cancel at worst answers 409, and a job submission only with an Idempotency-Key.
func (apiClient *client) do(ctx context.Context, method, path string, body any, hdr map[string]string) (*http.Response, []byte, error) {
	var payload []byte
	if body != nil {
		payload, _ = json.Marshal(body)
	}
	repeatable := method == "GET" || strings.HasSuffix(path, "/cancel") || hdr["Idempotency-Key"] != ""
	var delay time.Duration
	for attempt := 1; ; attempt++ {
		tok, err := apiClient.bearer(ctx)
		if err != nil {
			return nil, nil, err
		}
		resp, responseBody, err := apiClient.send(ctx, method, path, payload, hdr, tok)
		if err == nil || !repeatable || !transient(err) || attempt == retryAttempts {
			return resp, responseBody, err
		}
		delay = nextDelay(delay)
		fmt.Fprintf(os.Stderr, "cpctl: %v; retrying in %s\n", err, delay)
		if err := sleep(ctx, delay); err != nil {
			return nil, nil, err
		}
	}
}

func (apiClient *client) send(ctx context.Context, method, path string, payload []byte, hdr map[string]string, tok string) (*http.Response, []byte, error) {
	var requestBody io.Reader
	if payload != nil {
		requestBody = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, apiClient.base+path, requestBody)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	for header, value := range hdr {
		req.Header.Set(header, value)
	}
	resp, err := apiClient.http.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode >= 300 {
		var errorBody struct{ Error, Code string }
		if json.Unmarshal(responseBody, &errorBody) == nil && errorBody.Error != "" {
			msg := fmt.Sprintf("%s %s: HTTP %d %s: %s", method, path, resp.StatusCode, errorBody.Code, errorBody.Error)
			return resp, responseBody, statusError{resp.StatusCode, msg}
		}
		msg := fmt.Sprintf("%s %s: HTTP %d", method, path, resp.StatusCode)
		return resp, responseBody, statusError{resp.StatusCode, msg}
	}
	return resp, responseBody, nil
}

func (apiClient *client) printJSON(method, path string, body any) error {
	_, responseBody, err := apiClient.do(context.Background(), method, path, body, nil)
	if err != nil {
		return err
	}
	var out bytes.Buffer
	json.Indent(&out, responseBody, "", "  ")
	fmt.Println(out.String())
	return nil
}

type job struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	Ref       string `json:"ref"`
	CommitSHA string `json:"commit_sha"`
	ExitCode  *int   `json:"exit_code"`
	Error     string `json:"error"`
}

type paramFlags map[string]string

func (flags paramFlags) String() string { return "" }
func (flags paramFlags) Set(value string) error {
	key, val, ok := strings.Cut(value, "=")
	if !ok || key == "" {
		return fmt.Errorf("want key=value, got %q", value)
	}
	flags[key] = val
	return nil
}

func (apiClient *client) run(args []string) (int, error) {
	flagSet := flag.NewFlagSet("run", flag.ExitOnError)
	params := paramFlags{}
	flagSet.Var(params, "p", "parameter key=value (repeatable)")
	ref := flagSet.String("ref", "", "git ref (default: the action's default)")
	inputJob := flagSet.String("input-job", "", "job whose output this action reads (actions with input_from)")
	noWait := flagSet.Bool("no-wait", false, "print the job id and return immediately")

	// Accept flags before and after the action name.
	var action string
	for flagSet.Parse(args); flagSet.NArg() > 0; flagSet.Parse(args) {
		if action != "" {
			return 0, fmt.Errorf("unexpected argument %q", flagSet.Arg(0))
		}
		action, args = flagSet.Arg(0), flagSet.Args()[1:]
	}
	if action == "" {
		return 0, errors.New("missing ACTION")
	}

	hdr := map[string]string{}
	if id, attempt := os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_RUN_ATTEMPT"); id != "" {
		hdr["Idempotency-Key"] = id + "-" + attempt + "-" + os.Getenv("GITHUB_JOB") + "-" + action
	}
	body := map[string]any{"params": map[string]string(params)}
	if *ref != "" {
		body["ref"] = *ref
	}
	if *inputJob != "" {
		body["input_job_id"] = *inputJob
	}
	_, responseBody, err := apiClient.do(context.Background(), "POST", "/v1/actions/"+url.PathEscape(action)+"/jobs", body, hdr)
	if err != nil {
		return 0, err
	}
	var submitted job
	if err := json.Unmarshal(responseBody, &submitted); err != nil {
		return 0, err
	}
	if submitted.Ref != "" {
		fmt.Fprintf(os.Stderr, "job %s: %s at %s (%s)\n", submitted.ID, action, submitted.Ref, submitted.CommitSHA)
	} else {
		fmt.Fprintf(os.Stderr, "job %s: %s\n", submitted.ID, action)
	}
	setOutput("job_id", submitted.ID)
	if *noWait {
		fmt.Println(submitted.ID)
		return 0, nil
	}

	// A cancelled workflow sends SIGINT; forward it as a job cancel and keep streaming.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sig)
	go func() {
		<-sig
		fmt.Fprintln(os.Stderr, "cpctl: cancelling job", submitted.ID)
		apiClient.do(context.Background(), "POST", "/v1/jobs/"+submitted.ID+"/cancel", nil, nil)
	}()
	final, err := apiClient.stream(context.Background(), submitted.ID)
	if err != nil {
		return 0, err
	}
	setOutput("status", final.Status)
	fmt.Fprintf(os.Stderr, "job %s %s\n", final.ID, final.Status)
	if final.Status == "succeeded" {
		return 0, nil
	}
	if final.ExitCode != nil && *final.ExitCode > 0 {
		return *final.ExitCode, nil
	}
	return 1, nil
}

func (apiClient *client) result(args []string) error {
	flagSet := flag.NewFlagSet("result", flag.ExitOnError)
	outPath := flagSet.String("o", "", "write to this file instead of stdout")
	// Accept -o before and after the positional arguments.
	var positional []string
	for flagSet.Parse(args); flagSet.NArg() > 0; flagSet.Parse(args) {
		positional, args = append(positional, flagSet.Arg(0)), flagSet.Args()[1:]
	}
	if len(positional) != 2 {
		return errors.New("expected JOB_ID and NAME")
	}
	jobID, name := url.PathEscape(positional[0]), url.PathEscape(positional[1])
	_, content, err := apiClient.do(context.Background(), "GET", "/v1/jobs/"+jobID+"/results/"+name, nil, nil)
	if err != nil {
		return err
	}
	if *outPath == "" {
		_, err = os.Stdout.Write(content)
		return err
	}
	return os.WriteFile(*outPath, content, 0o644)
}

// stream copies the job log to stdout until the job is done, then returns its final state.
func (apiClient *client) stream(ctx context.Context, id string) (*job, error) {
	offset := "0"
	for {
		resp, chunk, err := apiClient.do(ctx, "GET", "/v1/jobs/"+id+"/logs?offset="+offset, nil, nil)
		if err != nil {
			return nil, err
		}
		os.Stdout.Write(chunk)
		offset = resp.Header.Get("X-Next-Offset")
		done := resp.Header.Get("X-Job-Status") != "queued" && resp.Header.Get("X-Job-Status") != "running"
		if done && len(chunk) == 0 {
			break
		}
		if len(chunk) == 0 {
			time.Sleep(2 * time.Second)
		}
	}
	_, body, err := apiClient.do(ctx, "GET", "/v1/jobs/"+id, nil, nil)
	if err != nil {
		return nil, err
	}
	var finalJob job
	return &finalJob, json.Unmarshal(body, &finalJob)
}

// devToken prints the unsigned claims token that -insecure-dev-auth accepts.
func devToken(args []string) {
	claims := map[string]string{}
	for _, argument := range args {
		key, value, ok := strings.Cut(argument, "=")
		if !ok {
			fatal(fmt.Errorf("want key=value, got %q", argument))
		}
		claims[key] = value
	}
	if claims["repository"] == "" {
		fatal(errors.New("repository=OWNER/NAME is required"))
	}
	if claims["repository_owner"] == "" {
		claims["repository_owner"], _, _ = strings.Cut(claims["repository"], "/")
	}
	claimsJSON, _ := json.Marshal(claims)
	fmt.Println(base64.RawURLEncoding.EncodeToString(claimsJSON))
}

func setOutput(key, value string) {
	outputPath := os.Getenv("GITHUB_OUTPUT")
	if outputPath == "" {
		return
	}
	if file, err := os.OpenFile(outputPath, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644); err == nil {
		fmt.Fprintf(file, "%s=%s\n", key, value)
		file.Close()
	}
}
