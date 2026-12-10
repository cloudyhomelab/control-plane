#!/usr/bin/env bash
# Downloads a finished job's results into a fresh directory and, if asked, appends one of them
# to the step summary. Inputs arrive in CP_* variables; see action.yml.
set -euo pipefail

names=()
while IFS= read -r line; do
  name="${line#"${line%%[![:space:]]*}"}"
  name="${name%"${name##*[![:space:]]}"}"
  [[ -z "$name" ]] && continue
  if [[ "$name" == */* || "$name" == .* ]]; then
    echo "::error::results: \"$name\" is not a plain file name" >&2
    exit 1
  fi
  names+=("$name")
done <<< "$CP_RESULTS"

if [[ -n "$CP_STEP_SUMMARY" ]] && ! printf '%s\n' "${names[@]}" | grep -qxF -- "$CP_STEP_SUMMARY"; then
  echo "::error::step-summary \"$CP_STEP_SUMMARY\" is not one of results" >&2
  exit 1
fi

dir="$(mktemp -d "$RUNNER_TEMP/controlplane-results.XXXXXX")"
for name in "${names[@]}"; do
  "$RUNNER_TEMP/cpctl" result "$CP_JOB_ID" "$name" -o "$dir/$name"
done
echo "results-dir=$dir" >> "$GITHUB_OUTPUT"

if [[ -n "$CP_STEP_SUMMARY" ]]; then
  # A fence longer than any backtick run in the file, so the file cannot close it.
  longest="$({ grep -o '`\+' "$dir/$CP_STEP_SUMMARY" || true; } | awk '{ if (length > max) max = length } END { print max + 0 }')"
  fence="$(printf '%*s' "$(( longest >= 3 ? longest + 1 : 3 ))" '' | tr ' ' '`')"
  {
    echo "$fence"
    cat "$dir/$CP_STEP_SUMMARY"
    # The file may not end in a newline, and the fence must start its own line.
    [[ -s "$dir/$CP_STEP_SUMMARY" && -n "$(tail -c 1 "$dir/$CP_STEP_SUMMARY")" ]] && echo
    echo "$fence"
  } >> "$GITHUB_STEP_SUMMARY"
fi
