package steps

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/pipeline"
)

// maxPipelineFileBytes is the largest file a pipeline-owned commit may introduce.
// Test tooling can leave multi-gigabyte artifacts (such as emulator disks) in
// the worktree, and once committed they stay in the gate and working
// repositories. A file already over the limit before the pipeline ran is the
// author's and stays allowed.
const maxPipelineFileBytes = 50 * 1024 * 1024

func largeFileRefusal(file string, size int64) error {
	return &pipeline.ProtectedPathError{
		Path:   file,
		Reason: fmt.Sprintf("%q is %d MiB, over the %d MiB limit for files added or grown by pipeline commits; remove or ignore it before retrying, or commit it yourself (or with Git LFS) if it belongs in the repository", file, size/(1024*1024), maxPipelineFileBytes/(1024*1024)),
	}
}

// refuseLargeFile checks one `git status` path before staging, because `git add`
// alone already writes the content to the shared object store.
func refuseLargeFile(sctx *pipeline.StepContext, file string) error {
	info, err := os.Lstat(filepath.Join(sctx.WorkDir, filepath.FromSlash(file)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check file size: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() <= maxPipelineFileBytes {
		return nil
	}
	if fileOverLimitAt(sctx, "HEAD", file) {
		return nil
	}
	lfs, err := storedThroughLFS(sctx, file)
	if err != nil {
		return fmt.Errorf("check file size: %w", err)
	}
	if lfs {
		return nil
	}
	return largeFileRefusal(file, info.Size())
}

// storedThroughLFS reports whether staging file commits only an LFS pointer.
// The attribute alone is not enough: without a configured filter, git stores
// the full content.
func storedThroughLFS(sctx *pipeline.StepContext, file string) (bool, error) {
	attr, err := stepGitRunRaw(sctx, "check-attr", "-z", "filter", "--", file)
	if err != nil {
		return false, err
	}
	if fields := strings.Split(attr, "\x00"); len(fields) < 3 || fields[2] != "lfs" {
		return false, nil
	}
	for _, key := range []string{"filter.lfs.process", "filter.lfs.clean"} {
		if value, err := stepGitRun(sctx, "config", "--get", key); err == nil && strings.TrimSpace(value) != "" {
			return true, nil
		}
	}
	return false, nil
}

// fileOverLimitAt reports whether file was already over the limit at rev. A
// path missing at rev, or any git failure, counts as not over, so the check
// refuses rather than lets a file through.
func fileOverLimitAt(sctx *pipeline.StepContext, rev, file string) bool {
	size, err := gitObjectSize(sctx, rev+":"+file)
	return err == nil && size > maxPipelineFileBytes
}

func gitObjectSize(sctx *pipeline.StepContext, object string) (int64, error) {
	out, err := stepGitRun(sctx, "cat-file", "-s", object)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(out), 10, 64)
}

// refuseLargeAgentCommits applies the same limit to commits a fix agent made
// itself. Each commit is checked, not just the final tree, because a file added
// and later deleted still ships in the branch history.
func refuseLargeAgentCommits(sctx *pipeline.StepContext, anchor, head string, chain []string) error {
	omitted, err := stepGitRun(sctx, "rev-list", "--objects", "--filter-print-omitted",
		fmt.Sprintf("--filter=blob:limit=%d", maxPipelineFileBytes+1), anchor+".."+head)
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
		raw, err := stepGitRunRaw(sctx, "diff-tree", "-r", "-z", "--raw", "--no-abbrev", "--no-commit-id", "--no-renames", "--diff-filter=d", sha)
		if err != nil {
			return fmt.Errorf("check agent commit file sizes: %w", err)
		}
		fields := strings.Split(strings.TrimSuffix(raw, "\x00"), "\x00")
		for i := 0; i+1 < len(fields); i += 2 {
			meta := strings.Fields(fields[i])
			if len(meta) < 5 || !large[meta[3]] || fileOverLimitAt(sctx, anchor, fields[i+1]) {
				continue
			}
			size, err := gitObjectSize(sctx, meta[3])
			if err != nil {
				return fmt.Errorf("check agent commit file sizes: %w", err)
			}
			return largeFileRefusal(fields[i+1], size)
		}
	}
	return nil
}
