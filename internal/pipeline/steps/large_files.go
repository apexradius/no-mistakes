package steps

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/pipeline"
)

// maxNewFileBytes is the largest new file a pipeline-owned commit may add. Test
// tooling can leave multi-gigabyte artifacts (such as emulator disks) in the
// worktree, and once committed they stay in the gate and working repositories.
const maxNewFileBytes = 50 * 1024 * 1024

func largeFileRefusal(file string, size int64) error {
	return &pipeline.ProtectedPathError{
		Path:   file,
		Reason: fmt.Sprintf("new file %q is %d MiB, over the %d MiB limit for pipeline commits; remove or ignore it before retrying, or commit it yourself (or with Git LFS) if it belongs in the repository", file, size/(1024*1024), maxNewFileBytes/(1024*1024)),
	}
}

// refuseLargeNewFile checks one `git status --porcelain=v1` entry before
// staging, because `git add` alone already writes the content to the shared
// object store. Tracked files stay allowed: the author put them there. Files
// stored through Git LFS commit only a pointer.
func refuseLargeNewFile(sctx *pipeline.StepContext, state, file string) error {
	if state != "??" && state[0] != 'A' && state[1] != 'A' {
		return nil
	}
	info, err := os.Lstat(filepath.Join(sctx.WorkDir, filepath.FromSlash(file)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check new file size: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() <= maxNewFileBytes {
		return nil
	}
	attr, err := stepGitRunRaw(sctx, "check-attr", "-z", "filter", "--", file)
	if err != nil {
		return fmt.Errorf("check new file size: %w", err)
	}
	if fields := strings.Split(attr, "\x00"); len(fields) >= 3 && fields[2] == "lfs" {
		return nil
	}
	return largeFileRefusal(file, info.Size())
}

// refuseLargeAgentCommits applies the same limit to commits a fix agent made
// itself. Each commit is checked, not just the final tree, because a file added
// and later deleted still ships in the branch history.
func refuseLargeAgentCommits(sctx *pipeline.StepContext, anchor, head string, chain []string) error {
	omitted, err := stepGitRun(sctx, "rev-list", "--objects", "--filter-print-omitted",
		fmt.Sprintf("--filter=blob:limit=%d", maxNewFileBytes+1), anchor+".."+head)
	if err != nil {
		return fmt.Errorf("check agent commit file sizes: %w", err)
	}
	large := map[string]bool{}
	for _, line := range strings.Split(omitted, "\n") {
		if oid, ok := strings.CutPrefix(strings.TrimSpace(line), "~"); ok {
			large[oid] = true
		}
	}
	if len(large) == 0 {
		return nil
	}
	for _, sha := range chain {
		raw, err := stepGitRunRaw(sctx, "diff-tree", "-r", "-z", "--raw", "--no-abbrev", "--no-commit-id", "--no-renames", "--diff-filter=A", sha)
		if err != nil {
			return fmt.Errorf("check agent commit file sizes: %w", err)
		}
		fields := strings.Split(strings.TrimSuffix(raw, "\x00"), "\x00")
		for i := 0; i+1 < len(fields); i += 2 {
			meta := strings.Fields(fields[i])
			if len(meta) < 5 || !large[meta[3]] {
				continue
			}
			var size int64
			out, err := stepGitRun(sctx, "cat-file", "-s", meta[3])
			if err == nil {
				_, err = fmt.Sscan(out, &size)
			}
			if err != nil {
				return fmt.Errorf("check agent commit file sizes: %w", err)
			}
			return largeFileRefusal(fields[i+1], size)
		}
	}
	return nil
}
