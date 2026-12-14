package main

// Smoke test of the binary for issue #57: `poll -stages ...`.
//
//   - An unknown name, an empty list or an argument that is not a flag
//     (`poll score`): exit code 2, the five names in the output, and
//     nothing runs (no request, no log line of a stage).
//   - The first log line names the stages that run and the skipped ones.
//   - Without fetch and detail, the Workday Python check does not run. In
//     the temp folder there is no venv/, so a check that runs always logs
//     "workday python ...": the control run with fetch shows that.
//
// No network: every request would reach the counting proxy.

import (
	"errors"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// workdayCheckLog is the start of the line the Workday Python check logs
// when that Python cannot import curl_cffi.
const workdayCheckLog = "workday python "

func TestBinary_PollStages(t *testing.T) {
	workDir := t.TempDir()
	proxy := startCountingProxy(t)
	gogetjob := buildGogetjob(t, workDir, proxy.url)
	dbArgs := []string{"-db", workDir + "/test.db"}
	gogetjob.runWantExitZero(t, append(dbArgs, "migrate")...)
	gogetjob.runWantExitZero(t, append(dbArgs, "company", "add", "greenhouse", "example-co", "Example Co")...) // made up
	pollArgs := append(dbArgs, "-config", workDir+"/no-config.yaml", "-prefilter", workDir+"/no-prefilter.yaml", "poll")
	poll := func(flagsAfterPoll ...string) (string, error) {
		output, err := gogetjob.run(t, slices.Concat(pollArgs, flagsAfterPoll)...)
		return string(output), err
	}

	badFlags := [][]string{
		{"-stages", "scoring"}, // unknown name
		{"-stages", ""},        // empty list
		{"score"},              // -stages forgotten: must not run all five
	}
	for _, flags := range badFlags {
		t.Run(strings.Join(flags, " ")+": exit 2, names listed, nothing runs", func(t *testing.T) {
			output, err := poll(flags...)
			if exitCode := exitCodeOf(err); exitCode != 2 {
				t.Errorf("exit code = %d, want 2; output:\n%s", exitCode, output)
			}
			if !strings.Contains(output, "fetch,prefilter,detail,score,notify") {
				t.Errorf("output does not list the five names:\n%s", output)
			}
			if strings.Contains(output, "match:") || strings.Contains(output, workdayCheckLog) {
				t.Errorf("output shows work done, want none:\n%s", output)
			}
			if requests := proxy.requests.Load(); requests != 0 {
				t.Errorf("%d requests sent, want 0", requests)
			}
		})
	}

	t.Run("-stages score: first log line, no Workday check, no request", func(t *testing.T) {
		output, err := poll("-stages", "score")
		if err != nil {
			t.Fatalf("poll -stages score: %v; output:\n%s", err, output)
		}
		firstLine, _, _ := strings.Cut(output, "\n")
		if want := "poll: stages=score skipped=fetch,prefilter,detail,notify"; !strings.HasSuffix(firstLine, want) {
			t.Errorf("first log line = %q, want it to end with %q", firstLine, want)
		}
		if strings.Contains(output, workdayCheckLog) {
			t.Errorf("the Workday Python check ran, want not: neither fetch nor detail is chosen; output:\n%s", output)
		}
		if requests := proxy.requests.Load(); requests != 0 {
			t.Errorf("%d requests sent, want 0", requests)
		}
	})

	// Control: with fetch the check runs and logs, so its absence above
	// proves something. The exit code is not checked: the fetch fails at
	// the proxy.
	t.Run("control: -stages fetch runs the Workday check", func(t *testing.T) {
		output, _ := poll("-stages", "fetch")
		if !strings.Contains(output, workdayCheckLog) {
			t.Errorf("output has no %q line: the control fails, so the check above proves nothing; output:\n%s", workdayCheckLog, output)
		}
	})
}

// exitCodeOf returns the exit code of a finished run: 0 for a nil err,
// -1 when the run did not get as far as an exit code.
func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}
