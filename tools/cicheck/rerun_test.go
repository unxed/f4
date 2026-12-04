package cicheck

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// rerunStubGH answers `gh api [--paginate] [-X METHOD] <path> [--jq <filter>]`:
// a GET from <path>.json in STUB_DIR through the real jq, failing like an API
// error when there is no such file; any other method is appended to CALLS.
const rerunStubGH = `#!/usr/bin/env bash
set -euo pipefail
[ "$1" = api ] || exit 2
shift
method=GET
filter=.
path=""
while [ $# -gt 0 ]; do
  case "$1" in
    --paginate) shift ;;
    -X) method=$2; shift 2 ;;
    --jq) filter=$2; shift 2 ;;
    *) path=$1; shift ;;
  esac
done
if [ "$method" != GET ]; then
  echo "$method $path" >> "$CALLS"
  exit 0
fi
path=${path%%\?*}
file="$STUB_DIR/$(printf '%s' "$path" | tr '/' '_').json"
[ -f "$file" ] || { echo "gh: Not Found (HTTP 404)" >&2; exit 1; }
jq -r "$filter" "$file"
`

// rerunStep returns the decide step of rerun-unacquired.yml: its script and
// its environment as the workflow sets it.
func rerunStep(t *testing.T) (string, map[string]string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "rerun-unacquired.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Jobs map[string]struct {
			Steps []struct {
				ID  string            `yaml:"id"`
				Run string            `yaml:"run"`
				Env map[string]string `yaml:"env"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &wf); err != nil {
		t.Fatal(err)
	}
	for _, step := range wf.Jobs["rerun"].Steps {
		if step.ID == "decide" {
			return step.Run, step.Env
		}
	}
	t.Fatal("rerun-unacquired.yml: the rerun job has no step with id decide")
	return "", nil
}

// TestRerunOnlyRunsThatNoRunnerWasFoundFor runs the step that reruns a CI
// run's failed jobs. A rerun hides a failure from whoever would look at it, so
// it may happen only when every failed job is one GitHub found no runner for:
// a failing test, a run a newer push superseded, a job that ran out of time,
// a job with no failure annotation at all, an API error, and a run already
// rerun twice must all leave the run alone.
func TestRerunOnlyRunsThatNoRunnerWasFoundFor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the step is bash run on an ubuntu runner")
	}
	for _, tool := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	script, env := rerunStep(t)
	unacquired := env["UNACQUIRED"]
	if unacquired != "The job was not acquired by Runner of type hosted even after multiple attempts" {
		t.Fatalf("UNACQUIRED is %q, not GitHub's message for a job no runner was found for", unacquired)
	}
	maxAttempts, err := strconv.Atoi(env["MAX_ATTEMPTS"])
	if err != nil || maxAttempts < 2 {
		t.Fatalf("MAX_ATTEMPTS is %q, want a number of at least 2", env["MAX_ATTEMPTS"])
	}

	const runID = "77"
	jobsPath := func(attempt int) string {
		return "repos/o/r/actions/runs/" + runID + "/attempts/" + strconv.Itoa(attempt) + "/jobs"
	}
	jobs := func(entries ...string) string { return `{"jobs":[` + strings.Join(entries, ",") + `]}` }
	job := func(id, name, conclusion string) string {
		return `{"id":` + id + `,"name":` + strconv.Quote(name) + `,"conclusion":` + strconv.Quote(conclusion) + `}`
	}
	annotation := func(level, message string) string {
		return `{"annotation_level":` + strconv.Quote(level) + `,"message":` + strconv.Quote(message) + `}`
	}
	annotations := func(entries ...string) string { return `[` + strings.Join(entries, ",") + `]` }
	const capacity = "Due to capacity constraints, jobs targeting macOS arm64 runners may experience longer queue times."
	const node20 = "Node.js 20 is deprecated. The following actions target Node.js 20 but are being forced to run on Node.js 24"
	noRunner := annotations(annotation("failure", unacquired), annotation("notice", capacity))

	cases := []struct {
		name    string
		attempt int
		files   map[string]string // API path -> response; a missing path is an API error
		want    bool
	}{
		{"one cell found no runner", 1, map[string]string{
			jobsPath(1):                          jobs(job("1", "Lint (0)", "success"), job("2", "Test (darwin/arm64 A-D)", "cancelled")),
			"repos/o/r/check-runs/2/annotations": noRunner,
		}, true},
		{"two cells found no runner, a warning beside", 1, map[string]string{
			jobsPath(1):                          jobs(job("2", "Test (darwin/arm64 A-D)", "cancelled"), job("3", "Test (darwin/arm64 rest)", "cancelled")),
			"repos/o/r/check-runs/2/annotations": noRunner,
			"repos/o/r/check-runs/3/annotations": annotations(annotation("warning", node20), annotation("failure", unacquired)),
		}, true},
		{"the second attempt found no runner either", 2, map[string]string{
			jobsPath(2):                          jobs(job("2", "Test (darwin/arm64 A-D)", "cancelled")),
			"repos/o/r/check-runs/2/annotations": noRunner,
		}, true},
		{"a test failed beside it", 1, map[string]string{
			jobsPath(1):                          jobs(job("2", "Test (darwin/arm64 A-D)", "cancelled"), job("4", "Race (shard 0)", "failure")),
			"repos/o/r/check-runs/2/annotations": noRunner,
			"repos/o/r/check-runs/4/annotations": annotations(annotation("failure", "Process completed with exit code 1.")),
		}, false},
		{"a newer push superseded the run", 1, map[string]string{
			jobsPath(1):                          jobs(job("5", "Test (linux/amd64)", "cancelled")),
			"repos/o/r/check-runs/5/annotations": annotations(annotation("failure", "Canceling since a higher priority waiting request for CI-refs/heads/main exists")),
		}, false},
		{"a cell ran out of time", 1, map[string]string{
			jobsPath(1):                          jobs(job("6", "Test (windows/amd64 rest)", "cancelled")),
			"repos/o/r/check-runs/6/annotations": annotations(annotation("failure", "The job has exceeded the maximum execution time of 30m0s"), annotation("failure", "The operation was canceled.")),
		}, false},
		{"a job failed with no failure annotation", 1, map[string]string{
			jobsPath(1):                          jobs(job("7", "Quality", "failure")),
			"repos/o/r/check-runs/7/annotations": annotations(annotation("warning", node20)),
		}, false},
		{"no job failed", 1, map[string]string{
			jobsPath(1): jobs(job("1", "Lint (0)", "success")),
		}, false},
		{"the jobs cannot be listed", 1, map[string]string{}, false},
		{"the annotations cannot be read", 1, map[string]string{
			jobsPath(1): jobs(job("2", "Test (darwin/arm64 A-D)", "cancelled")),
		}, false},
		{"the run was rerun as often as allowed", maxAttempts, map[string]string{
			jobsPath(maxAttempts):                jobs(job("2", "Test (darwin/arm64 A-D)", "cancelled")),
			"repos/o/r/check-runs/2/annotations": noRunner,
		}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			stubs := filepath.Join(dir, "api")
			for _, d := range []string{bin, stubs} {
				if err := os.Mkdir(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(rerunStubGH), 0o700); err != nil { //nolint:gosec // G306: the stub is a command PATH must find, so it is executable; t.TempDir() file.
				t.Fatal(err)
			}
			for path, body := range tc.files {
				name := strings.ReplaceAll(path, "/", "_") + ".json"
				if err := os.WriteFile(filepath.Join(stubs, name), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			stepFile := filepath.Join(dir, "step.sh")
			if err := os.WriteFile(stepFile, []byte(script), 0o600); err != nil {
				t.Fatal(err)
			}
			output := filepath.Join(dir, "output")
			calls := filepath.Join(dir, "calls")

			cmd := exec.Command("bash", stepFile)
			cmd.Env = append(os.Environ(),
				"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"STUB_DIR="+stubs,
				"CALLS="+calls,
				"GH_TOKEN=stub",
				"REPO=o/r",
				"RUN_ID="+runID,
				"ATTEMPT="+strconv.Itoa(tc.attempt),
				"MAX_ATTEMPTS="+env["MAX_ATTEMPTS"],
				"UNACQUIRED="+unacquired,
				"GITHUB_OUTPUT="+output,
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("the step failed: %v\n%s", err, out)
			}
			got, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			if want := "rerun=" + strconv.FormatBool(tc.want) + "\n"; string(got) != want {
				t.Errorf("GITHUB_OUTPUT = %q, want %q\n%s", got, want, out)
			}
			posted, _ := os.ReadFile(calls)
			wantCalls := ""
			if tc.want {
				wantCalls = "POST repos/o/r/actions/runs/" + runID + "/rerun-failed-jobs\n"
			}
			if string(posted) != wantCalls {
				t.Errorf("API writes = %q, want %q", posted, wantCalls)
			}
		})
	}
}
