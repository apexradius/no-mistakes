package steps

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

const testFiftyMiB = 50 * 1024 * 1024

// writeSparseFile creates a file of the given size without writing its bytes.
func writeSparseFile(t *testing.T, dir, name string, size int64) {
	t.Helper()
	file := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(file, size); err != nil {
		t.Fatal(err)
	}
}

func requireLargeFileRefusal(t *testing.T, err error, name string) {
	t.Helper()
	var refusal *pipeline.ProtectedPathError
	if !errors.As(err, &refusal) {
		t.Fatalf("expected a large-file refusal, got %v", err)
	}
	if refusal.Path != name || !strings.Contains(err.Error(), "50 MiB") {
		t.Fatalf("refusal must name %s and the limit: %v", name, err)
	}
	outcome := pipeline.ProtectedPathOutcome(err)
	if outcome == nil || !outcome.NeedsApproval || !pipeline.HasProtectedPathRefusal(outcome.Findings) {
		t.Fatalf("refusal must park for a person: %+v", outcome)
	}
}

func TestLargeFile_AllAutomaticCommitPathsRefuseWithoutMutation(t *testing.T) {
	t.Parallel()
	for _, caller := range []struct {
		name string
		run  func(*pipeline.StepContext) error
	}{
		{"fix", func(sctx *pipeline.StepContext) error {
			return commitAgentFixes(sctx, types.StepDocument, "update docs", "")
		}},
		{"push", func(sctx *pipeline.StepContext) error {
			_, err := (&PushStep{}).Execute(sctx)
			return err
		}},
		{"ci", func(sctx *pipeline.StepContext) error {
			_, err := (&CIStep{}).commitRepair(sctx, "repair checks", nil)
			return err
		}},
	} {
		t.Run(caller.name, func(t *testing.T) {
			t.Parallel()
			dir, baseSHA, headSHA := setupGitRepo(t)
			sctx := newTestContextWithDBRecords(t, &mockAgent{}, dir, baseSHA, headSHA, config.Commands{})
			const disk = ".sandbox/avd/userdata ü.img"
			writeSparseFile(t, dir, disk, testFiftyMiB+1)
			before := gitCmd(t, dir, "count-objects")
			requireLargeFileRefusal(t, caller.run(sctx), disk)
			if got := gitCmd(t, dir, "rev-parse", "HEAD"); got != headSHA {
				t.Errorf("HEAD advanced from %s to %s", headSHA, got)
			}
			if got := gitCmd(t, dir, "diff", "--cached", "--name-only"); got != "" {
				t.Errorf("refusal staged changes: %q", got)
			}
			if got := gitCmd(t, dir, "count-objects"); got != before {
				t.Errorf("refusal wrote the file into the object store: %s, was %s", got, before)
			}
			if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(disk))); err != nil {
				t.Errorf("refusal removed the file: %v", err)
			}
		})
	}
}

func TestLargeFile_Staging(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		prepare func(*testing.T, string)
		blocked bool
	}{
		{"exactly_at_limit", func(t *testing.T, dir string) {
			writeSparseFile(t, dir, "big.bin", testFiftyMiB)
		}, false},
		{"over_limit", func(t *testing.T, dir string) {
			writeSparseFile(t, dir, "big.bin", testFiftyMiB+1)
		}, true},
		{"grew_after_agent_staged_it", func(t *testing.T, dir string) {
			writeSparseFile(t, dir, "big.bin", 10)
			gitCmd(t, dir, "add", "big.bin")
			writeSparseFile(t, dir, "big.bin", testFiftyMiB+1)
		}, true},
		{"small_tracked_file_grows_over_limit", func(t *testing.T, dir string) {
			writeSparseFile(t, dir, "big.bin", 10)
			gitCmd(t, dir, "add", "big.bin")
			gitCmd(t, dir, "commit", "-m", "author adds asset")
			writeSparseFile(t, dir, "big.bin", testFiftyMiB+1)
		}, true},
		{"tracked_file_already_over_limit", func(t *testing.T, dir string) {
			writeSparseFile(t, dir, "big.bin", testFiftyMiB+1)
			gitCmd(t, dir, "add", "big.bin")
			gitCmd(t, dir, "commit", "-m", "author adds large asset")
			writeSparseFile(t, dir, "big.bin", testFiftyMiB+2)
		}, false},
		{"lfs_attribute_without_lfs_filter", func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("*.bin filter=lfs\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			writeSparseFile(t, dir, "big.bin", testFiftyMiB+1)
		}, true},
		{"lfs_pointer", func(t *testing.T, dir string) {
			// A clean filter that stores a short pointer, as Git LFS does.
			gitCmd(t, dir, "config", "filter.lfs.clean", "cat >/dev/null; echo pointer")
			if err := os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("*.bin filter=lfs\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			writeSparseFile(t, dir, "big.bin", testFiftyMiB+1)
		}, false},
		{"ignored_file", func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("*.bin\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			writeSparseFile(t, dir, "big.bin", testFiftyMiB+1)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, baseSHA, headSHA := setupGitRepo(t)
			sctx := newTestContext(t, &mockAgent{}, dir, baseSHA, headSHA, config.Commands{})
			tc.prepare(t, dir)
			err := stagePipelineChanges(sctx)
			if tc.blocked {
				requireLargeFileRefusal(t, err, "big.bin")
				return
			}
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLargeFile_AgentCommitIsRefusedEvenAfterItDeletesTheFile(t *testing.T) {
	t.Parallel()
	for _, deleted := range []bool{false, true} {
		name := "kept"
		if deleted {
			name = "deleted_later"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir, baseSHA, headSHA := setupGitRepo(t)
			sctx := newTestContextWithDBRecords(t, &mockAgent{}, dir, baseSHA, headSHA, config.Commands{})
			writeSparseFile(t, dir, "avd/disk ü.img", testFiftyMiB+1)
			gitCmd(t, dir, "add", "-A")
			gitCmd(t, dir, "commit", "-m", "agent commit")
			if deleted {
				gitCmd(t, dir, "rm", "-q", "avd/disk ü.img")
				gitCmd(t, dir, "commit", "-m", "agent cleanup")
			}
			agentHead := gitCmd(t, dir, "rev-parse", "HEAD")
			err := commitAgentFixes(sctx, types.StepTest, "fix tests", "")
			requireLargeFileRefusal(t, err, "avd/disk ü.img")
			if got := gitCmd(t, dir, "rev-parse", "HEAD"); got != agentHead {
				t.Errorf("refusal moved HEAD to %s", got)
			}
			if sctx.Run.HeadSHA != headSHA {
				t.Errorf("refusal recorded the refused head %s", sctx.Run.HeadSHA)
			}

			// Resolving the commit lets the same step finish.
			gitCmd(t, dir, "reset", "-q", "--hard", headSHA)
			if err := os.WriteFile(filepath.Join(dir, "fix.txt"), []byte("fix\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := commitAgentFixes(sctx, types.StepTest, "fix tests", ""); err != nil {
				t.Fatalf("retry after resolution: %v", err)
			}
			if got := gitCmd(t, dir, "show", "HEAD:fix.txt"); got != "fix" {
				t.Errorf("retry lost the fix: %q", got)
			}
		})
	}
}

func TestLargeFile_AgentCommitChainGrowth(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		sizes   []int64
		author  int64
		blocked bool
	}{
		{"small_file_grown_in_later_commit", []int64{10, testFiftyMiB + 1}, 0, true},
		{"author_file_already_over_limit", []int64{testFiftyMiB + 2}, testFiftyMiB + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, baseSHA, headSHA := setupGitRepo(t)
			if tc.author > 0 {
				writeSparseFile(t, dir, "big.bin", tc.author)
				gitCmd(t, dir, "add", "-A")
				gitCmd(t, dir, "commit", "-m", "author asset")
				headSHA = gitCmd(t, dir, "rev-parse", "HEAD")
			}
			sctx := newTestContextWithDBRecords(t, &mockAgent{}, dir, baseSHA, headSHA, config.Commands{})
			for _, size := range tc.sizes {
				writeSparseFile(t, dir, "big.bin", size)
				gitCmd(t, dir, "add", "-A")
				gitCmd(t, dir, "commit", "-m", "agent commit")
			}
			err := commitAgentFixes(sctx, types.StepTest, "fix tests", "")
			if tc.blocked {
				requireLargeFileRefusal(t, err, "big.bin")
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}
