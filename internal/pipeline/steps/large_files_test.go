package steps

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/agent"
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
		{"lfs_filter_that_fails", func(t *testing.T, dir string) {
			gitCmd(t, dir, "config", "filter.lfs.clean", "false")
			if err := os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("*.bin filter=lfs\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			writeSparseFile(t, dir, "big.bin", testFiftyMiB+1)
		}, true},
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
				if got := gitCmd(t, dir, "ls-files", "-s", "big.bin"); strings.Contains(got, "big.bin") {
					if size := gitCmd(t, dir, "cat-file", "-s", ":big.bin"); size != "10" {
						t.Errorf("refusal staged the large content: %s bytes", size)
					}
				}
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

func TestLargeFile_AgentCommitReusesExistingLargeBlob(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"rename", "copy"} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			dir, baseSHA, _ := setupGitRepo(t)
			writeSparseFile(t, dir, "old.bin", testFiftyMiB+1)
			gitCmd(t, dir, "add", "-A")
			gitCmd(t, dir, "commit", "-m", "author asset")
			headSHA := gitCmd(t, dir, "rev-parse", "HEAD")
			sctx := newTestContextWithDBRecords(t, &mockAgent{}, dir, baseSHA, headSHA, config.Commands{})
			if op == "rename" {
				gitCmd(t, dir, "mv", "old.bin", "new.bin")
			} else {
				writeSparseFile(t, dir, "new.bin", testFiftyMiB+1)
				gitCmd(t, dir, "add", "new.bin")
			}
			gitCmd(t, dir, "commit", "-m", "agent commit")
			requireLargeFileRefusal(t, commitAgentFixes(sctx, types.StepTest, "fix tests", ""), "new.bin")
		})
	}
}

// A CI refusal normally records the agent's head so staged leftovers can be
// finished later. A refused commit must not be recorded that way, or an
// unchanged retry would treat it as accepted and publish it.
func TestLargeFile_CIRetryKeepsRefusingAnAgentCommit(t *testing.T) {
	t.Parallel()
	for _, rebased := range []bool{false, true} {
		for _, revalidate := range []bool{false, true} {
			name := "publish"
			if revalidate {
				name = "revalidate"
			}
			if rebased {
				name += "_rebased"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				calls := 0
				f := newCIRepairFixture(t, revalidate, nil)
				if rebased {
					gitCmd(t, f.dir, "checkout", "main")
					if err := os.WriteFile(filepath.Join(f.dir, "feature.txt"), []byte("base change\n"), 0o644); err != nil {
						t.Fatal(err)
					}
					// A large file the base branch already carries is not the agent's.
					writeSparseFile(t, f.dir, "base-asset.bin", testFiftyMiB+1)
					gitCmd(t, f.dir, "add", "-A")
					gitCmd(t, f.dir, "commit", "-m", "advance conflicting base")
					gitCmd(t, f.dir, "push", "origin", "main")
					gitCmd(t, f.dir, "checkout", "feature")
					f.sctx.Env = fakeCIGHMergeable(t, "OPEN", `[]`, "CONFLICTING")
				}
				f.sctx.Agent = &mockAgent{name: "test", runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
					calls++
					if rebased {
						if _, err := stepGitRun(f.sctx, "rebase", "main"); err == nil {
							t.Error("fixture rebase must conflict")
						}
						if err := os.WriteFile(filepath.Join(f.dir, "feature.txt"), []byte("base change\nresolved feature\n"), 0o644); err != nil {
							t.Fatal(err)
						}
						gitCmd(t, f.dir, "add", "feature.txt")
						gitCmd(t, f.dir, "-c", "core.editor=true", "rebase", "--continue")
					}
					writeSparseFile(t, f.dir, "disk.img", testFiftyMiB+1)
					gitCmd(t, f.dir, "add", "-A")
					gitCmd(t, f.dir, "commit", "-m", "agent repair")
					return &agent.Result{Output: json.RawMessage(`{"summary":"repair CI","code_change_needed":true,"findings":[],"tested":["go test ./..."],"testing_summary":"re-verified the repaired behaviour","artifacts":[],"scenarios":[{"name":"the repaired behaviour works for a user","result":"pass","live":true,"evidence":"go test ./...","reason":""}],"verdict":"go"}`)}, nil
				}}
				requireRefused := func(stage string) *pipeline.StepOutcome {
					t.Helper()
					outcome, err := f.run(t)
					if err != nil || outcome == nil || !pipeline.HasProtectedPathRefusal(outcome.Findings) || !strings.Contains(outcome.Findings, "disk.img") {
						t.Fatalf("%s did not refuse disk.img: %+v, %v", stage, outcome, err)
					}
					if f.sctx.Run.HeadSHA != f.headSHA || f.remoteHead(t) != f.headSHA {
						t.Fatalf("%s accepted the refused commit: recorded=%s remote=%s", stage, f.sctx.Run.HeadSHA, f.remoteHead(t))
					}
					return outcome
				}
				outcome := requireRefused("repair")
				persistCIRefusal(t, f, outcome)
				f.sctx.Fixing = true
				f.sctx.PreviousFindings = outcome.Findings
				requireRefused("unchanged retry")
				if calls != 1 {
					t.Fatalf("retry reran the fixer: %d calls", calls)
				}
			})
		}
	}
}
