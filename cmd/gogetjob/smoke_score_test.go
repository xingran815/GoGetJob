package main

// Smoke test of the binary for issue #64: the exit codes of `score -job`.
//
//   - A list with one entry that is not a job id: exit code 2 before
//     anything runs, so no database file.
//   - A job that failed (here: an unknown id): exit code 1.
//
// No network: every request, the API's included, would reach the counting
// proxy, and neither run may send one.

import (
	"errors"
	"io/fs"
	"os"
	"slices"
	"testing"
)

func TestBinary_ScoreExitCodes(t *testing.T) {
	workDir := t.TempDir()
	proxy := startCountingProxy(t)
	gogetjob := buildGogetjob(t, workDir, proxy.url)
	gogetjob.env = append(slices.Clone(gogetjob.env),
		"ANTHROPIC_API_KEY=made-up-test-key",
		"ANTHROPIC_BASE_URL="+proxy.url, // a call to the API would be counted too
	)
	dbPath := workDir + "/test.db"
	args := []string{"-db", dbPath, "-config", workDir + "/no-config.yaml", "-score-profile", writeTestFile(t, "score-profile.md", testScoreProfile), "score", "-job"}

	t.Run("a bad list: 2, and no database file", func(t *testing.T) {
		output, err := gogetjob.run(t, append(args, "1,abc")...)
		if exitCode := exitCodeOf(err); exitCode != 2 {
			t.Errorf("exit code = %d, want 2; output:\n%s", exitCode, output)
		}
		if _, err := os.Stat(dbPath); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("stat %s: err = %v, want no database file", dbPath, err)
		}
	})

	t.Run("failed jobs: 1", func(t *testing.T) {
		gogetjob.runWantExitZero(t, "-db", dbPath, "migrate")
		output, err := gogetjob.run(t, append(args, "98,99")...) // an empty database: both unknown
		if exitCode := exitCodeOf(err); exitCode != 1 {
			t.Errorf("exit code = %d, want 1; output:\n%s", exitCode, output)
		}
	})

	if requests := proxy.requests.Load(); requests != 0 {
		t.Errorf("%d requests sent, want 0", requests)
	}
}
