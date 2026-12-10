// Package api exposes the action catalog and jobs over HTTP.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/cloudyhomelab/control-plane/internal/auth"
	"github.com/cloudyhomelab/control-plane/internal/config"
	"github.com/cloudyhomelab/control-plane/internal/jobs"
	"github.com/cloudyhomelab/control-plane/internal/logs"
	"github.com/cloudyhomelab/control-plane/internal/params"
	"github.com/cloudyhomelab/control-plane/internal/policy"
	"github.com/cloudyhomelab/control-plane/internal/source"
)

const maxLogChunk = 1 << 20

type Server struct {
	cfg      *config.Config
	store    *jobs.Store
	mgr      *jobs.Manager
	src      *source.Source
	verifier auth.Verifier
	runs     approvalSource
}

func New(cfg *config.Config, store *jobs.Store, mgr *jobs.Manager, src *source.Source, verifier auth.Verifier, runs approvalSource) *Server {
	return &Server{cfg: cfg, store: store, mgr: mgr, src: src, verifier: verifier, runs: runs}
}

func (server *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(writer http.ResponseWriter, request *http.Request) { writer.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /v1/actions", server.authed(server.listActions))
	mux.HandleFunc("POST /v1/actions/{name}/jobs", server.authed(server.submit))
	mux.HandleFunc("GET /v1/jobs/{id}", server.authed(server.withJob(server.getJob)))
	mux.HandleFunc("GET /v1/jobs/{id}/logs", server.authed(server.withJob(server.getLogs)))
	mux.HandleFunc("GET /v1/jobs/{id}/results/{name}", server.authed(server.withJob(server.getResult)))
	mux.HandleFunc("POST /v1/jobs/{id}/cancel", server.authed(server.withJob(server.cancel)))
	return logRequests(mux)
}

type apiError struct {
	status int
	code   string
	msg    string
}

func (apiErr *apiError) Error() string { return apiErr.msg }

func errf(status int, code, format string, args ...any) *apiError {
	return &apiError{status: status, code: code, msg: fmt.Sprintf(format, args...)}
}

func writeJSON(writer http.ResponseWriter, status int, value any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	json.NewEncoder(writer).Encode(value)
}

func writeErr(writer http.ResponseWriter, err error) {
	var apiErr *apiError
	if !errors.As(err, &apiErr) {
		slog.Error("internal error", "err", err)
		apiErr = errf(http.StatusInternalServerError, "internal", "internal error")
	}
	writeJSON(writer, apiErr.status, map[string]string{"error": apiErr.msg, "code": apiErr.code})
}

type handler func(writer http.ResponseWriter, request *http.Request, claims policy.Claims) error

func (server *Server) authed(next handler) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		tok, err := auth.BearerToken(request)
		if err != nil {
			writeErr(writer, errf(http.StatusUnauthorized, "unauthenticated", "%v", err))
			return
		}
		claims, err := server.verifier.Verify(request.Context(), tok)
		if err != nil {
			slog.Warn("token rejected", "err", err)
			writeErr(writer, errf(http.StatusUnauthorized, "unauthenticated", "invalid token"))
			return
		}
		if err := next(writer, request, claims); err != nil {
			writeErr(writer, err)
		}
	}
}

type jobHandler func(writer http.ResponseWriter, request *http.Request, claims policy.Claims, job *jobs.Job) error

// withJob loads the job and hides it from callers outside its repository (unless admin).
func (server *Server) withJob(next jobHandler) handler {
	return func(writer http.ResponseWriter, request *http.Request, claims policy.Claims) error {
		job, err := server.store.Get(request.Context(), request.PathValue("id"))
		if errors.Is(err, jobs.ErrNotFound) || (err == nil && !server.canSee(claims, job)) {
			return errf(http.StatusNotFound, "not_found", "job not found")
		}
		if err != nil {
			return err
		}
		return next(writer, request, claims, job)
	}
}

func (server *Server) canSee(claims policy.Claims, job *jobs.Job) bool {
	return job.Repository == claims["repository"] || policy.Allowed(server.cfg.Server.Admins, claims)
}

type actionInfo struct {
	Name        string                  `json:"name"`
	Description string                  `json:"description,omitempty"`
	AllowedRefs []string                `json:"allowed_refs,omitempty"`
	InputFrom   string                  `json:"input_from,omitempty"`
	Approvers   []string                `json:"approvers,omitempty"`
	Params      map[string]*params.Spec `json:"params"`
}

func (server *Server) listActions(writer http.ResponseWriter, request *http.Request, claims policy.Claims) error {
	out := []actionInfo{}
	for _, name := range sortedActionNames(server.cfg) {
		action := server.cfg.Actions[name]
		if !policy.Allowed(action.Allow, claims) {
			continue
		}
		info := actionInfo{
			Name: name, Description: action.Description,
			AllowedRefs: action.AllowedRefs, InputFrom: action.InputFrom, Params: action.Params,
			Approvers: action.Approvers,
		}
		if action.InputFrom != "" {
			// Callers send no params here; they come from the input job.
			info.Params = params.Schema{}
		}
		out = append(out, info)
	}
	writeJSON(writer, http.StatusOK, out)
	return nil
}

type submitRequest struct {
	Ref        string            `json:"ref"`
	Params     map[string]string `json:"params"`
	InputJobID string            `json:"input_job_id"`
}

func (server *Server) submit(writer http.ResponseWriter, request *http.Request, claims policy.Claims) error {
	name := request.PathValue("name")
	action, ok := server.cfg.Actions[name]
	if !ok {
		return errf(http.StatusNotFound, "not_found", "unknown action %q", name)
	}
	deny := func(err *apiError) error {
		server.audit(request.Context(), claims, name, "", "deny", err.msg)
		return err
	}
	if !policy.Allowed(action.Allow, claims) {
		return deny(errf(http.StatusForbidden, "forbidden", "caller may not invoke %s", name))
	}
	if len(action.Approvers) > 0 {
		if err := server.checkApproval(request.Context(), claims, action); err != nil {
			var apiErr *apiError
			if errors.As(err, &apiErr) && apiErr.status == http.StatusForbidden {
				return deny(apiErr)
			}
			return err
		}
	}

	idemKey := request.Header.Get("Idempotency-Key")
	if idemKey != "" {
		if existing, err := server.store.ByIdempotencyKey(request.Context(), claims["repository"], idemKey); err == nil {
			if existing.Action != name {
				return errf(http.StatusConflict, "idempotency_conflict", "idempotency key was used for %s", existing.Action)
			}
			writeJSON(writer, http.StatusOK, existing)
			return nil
		} else if !errors.Is(err, jobs.ErrNotFound) {
			return err
		}
	}

	var req submitRequest
	dec := json.NewDecoder(http.MaxBytesReader(writer, request.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return errf(http.StatusBadRequest, "bad_request", "invalid body: %v", err)
	}

	job := &jobs.Job{
		ID: jobs.NewID(), Action: name, Status: jobs.Queued, LockKey: action.Lock,
		Repository: claims["repository"], Caller: claims, IdempotencyKey: idemKey, CreatedAt: time.Now(),
	}
	if action.InputFrom == "" {
		vals, err := action.Params.Validate(req.Params)
		if err != nil {
			return errf(http.StatusUnprocessableEntity, "invalid_params", "%v", err)
		}
		job.Params = vals
	} else if len(req.Params) > 0 {
		return errf(http.StatusUnprocessableEntity, "invalid_params", "%s takes its params from the input job", name)
	}
	switch {
	case action.InputFrom != "":
		if err := server.useInput(request.Context(), claims, action, &req, job); err != nil {
			var apiErr *apiError
			if errors.As(err, &apiErr) {
				return deny(apiErr)
			}
			return err
		}
	case req.InputJobID != "":
		return errf(http.StatusUnprocessableEntity, "invalid", "%s does not take input_job_id", name)
	case action.Repo == "":
		if req.Ref != "" {
			return errf(http.StatusUnprocessableEntity, "invalid", "%s does not take a ref", name)
		}
	default:
		job.Ref = req.Ref
		if job.Ref == "" {
			job.Ref = server.src.DefaultRef(action.Repo)
		}
	}

	// Actions without a repo have no ref to check.
	if action.Repo != "" && (!source.ValidRef(job.Ref) || !action.AllowedRefs.Match(job.Ref)) {
		return deny(errf(http.StatusUnprocessableEntity, "ref_not_allowed", "ref %q is not allowed for %s", job.Ref, name))
	}
	if action.RequireRefMatch && claims["ref"] != job.Ref {
		return deny(errf(http.StatusForbidden, "ref_mismatch", "token ref %q does not match %q", claims["ref"], job.Ref))
	}

	if action.Repo != "" && job.CommitSHA == "" {
		ctx, cancel := context.WithTimeout(request.Context(), 2*time.Minute)
		defer cancel()
		sha, err := server.src.Resolve(ctx, action.Repo, job.Ref)
		if err != nil {
			slog.Warn("resolve ref", "action", name, "ref", job.Ref, "err", err)
			return errf(http.StatusUnprocessableEntity, "ref_unresolved", "could not resolve %s", job.Ref)
		}
		job.CommitSHA = sha
	}

	if err := server.store.Create(request.Context(), job); err != nil {
		// A concurrent request with the same idempotency key won the insert.
		if idemKey != "" {
			if existing, err2 := server.store.ByIdempotencyKey(request.Context(), claims["repository"], idemKey); err2 == nil {
				writeJSON(writer, http.StatusOK, existing)
				return nil
			}
		}
		return err
	}
	server.audit(request.Context(), claims, name, job.ID, "allow", "")
	server.mgr.Enqueue(job)
	slog.Info("job queued", "job", job.ID, "action", name, "ref", job.Ref, "sha", job.CommitSHA, "repository", job.Repository)
	writeJSON(writer, http.StatusAccepted, job)
	return nil
}

// useInput points a job at the earlier job whose output it reads, and runs it at that job's
// commit with that job's params.
func (server *Server) useInput(ctx context.Context, claims policy.Claims, action *config.Action, req *submitRequest, job *jobs.Job) error {
	if req.InputJobID == "" {
		return errf(http.StatusUnprocessableEntity, "input_required", "%s requires input_job_id", action.Name)
	}
	input, err := server.store.Get(ctx, req.InputJobID)
	if errors.Is(err, jobs.ErrNotFound) || (err == nil && !server.canSee(claims, input)) {
		return errf(http.StatusNotFound, "not_found", "input job not found")
	}
	if err != nil {
		return err
	}
	switch {
	case input.Action != action.InputFrom:
		return errf(http.StatusConflict, "input_mismatch", "job %s is %s, not %s", input.ID, input.Action, action.InputFrom)
	case input.Status != jobs.Succeeded:
		return errf(http.StatusConflict, "input_not_succeeded", "input job is %s", input.Status)
	case req.Ref != "" && req.Ref != input.Ref:
		return errf(http.StatusConflict, "input_mismatch", "input job ran %s, not %s", input.Ref, req.Ref)
	}
	job.InputJobID, job.Ref, job.CommitSHA, job.Params = input.ID, input.Ref, input.CommitSHA, input.Params
	return nil
}

func (server *Server) getJob(writer http.ResponseWriter, request *http.Request, claims policy.Claims, job *jobs.Job) error {
	writeJSON(writer, http.StatusOK, job)
	return nil
}

// getLogs returns raw log bytes from ?offset=. X-Job-Status is read before the log,
// so a done status with an empty body means the caller has the whole log.
func (server *Server) getLogs(writer http.ResponseWriter, request *http.Request, claims policy.Claims, job *jobs.Job) error {
	offset, err := strconv.ParseInt(request.URL.Query().Get("offset"), 10, 64)
	if request.URL.Query().Get("offset") == "" {
		offset, err = 0, nil
	}
	if err != nil || offset < 0 {
		return errf(http.StatusBadRequest, "bad_request", "invalid offset")
	}
	chunk, next, err := logs.Read(server.mgr.LogFile(job.ID), offset, maxLogChunk)
	if err != nil {
		return err
	}
	writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
	writer.Header().Set("X-Next-Offset", strconv.FormatInt(next, 10))
	writer.Header().Set("X-Job-Status", string(job.Status))
	writer.Write(chunk)
	return nil
}

// getResult serves a file the job wrote in its job dir, if the job's action declares it.
func (server *Server) getResult(writer http.ResponseWriter, request *http.Request, claims policy.Claims, job *jobs.Job) error {
	name := request.PathValue("name")
	action, ok := server.cfg.Actions[job.Action]
	if !ok || !action.HasResult(name) {
		return errf(http.StatusNotFound, "not_found", "%s has no result %q", job.Action, name)
	}
	if !job.Status.Done() {
		return errf(http.StatusConflict, "not_done", "job is %s", job.Status)
	}
	file, err := server.mgr.OpenResult(job.ID, name)
	if errors.Is(err, jobs.ErrNoResult) {
		return errf(http.StatusNotFound, "not_found", "job did not write %q", name)
	}
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	writer.Header().Set("Content-Type", "application/octet-stream")
	size := strconv.FormatInt(info.Size(), 10)
	writer.Header().Set("Content-Length", size)
	io.Copy(writer, file)
	return nil
}

func (server *Server) cancel(writer http.ResponseWriter, request *http.Request, claims policy.Claims, job *jobs.Job) error {
	if job.Status.Done() {
		return errf(http.StatusConflict, "already_done", "job is %s", job.Status)
	}
	ok := server.mgr.Cancel(job.ID)
	server.audit(request.Context(), claims, job.Action, job.ID, "cancel", "")
	if !ok {
		return errf(http.StatusConflict, "not_active", "job is not active")
	}
	writeJSON(writer, http.StatusAccepted, map[string]string{"id": job.ID, "status": "cancelling"})
	return nil
}

func (server *Server) audit(ctx context.Context, claims policy.Claims, action, jobID, decision, reason string) {
	err := server.store.Audit(context.WithoutCancel(ctx), jobs.AuditEntry{
		Subject: claims["sub"], Repository: claims["repository"], RunID: claims["run_id"],
		Action: action, JobID: jobID, Decision: decision, Reason: reason,
	})
	if err != nil {
		slog.Error("audit", "err", err)
	}
}
