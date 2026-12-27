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

func largeFileRefusal(file string, size int64) *pipeline.ProtectedPathError {
	return &pipeline.ProtectedPathError{
		Path:   file,
		Reason: fmt.Sprintf("%q is %d MiB, over the %d MiB limit for files added or grown by pipeline commits; remove or ignore it before retrying, or commit it yourself (or with Git LFS) if it belongs in the repository", file, size/(1024*1024), maxPipelineFileBytes/(1024*1024)),
	}
}

// refuseLargeFile checks one `git status` path before staging, because `git add`
// alone already writes the content to the shared object store. It reports true
// for a large file allowed only because Git LFS should store it as a pointer.
func refuseLargeFile(sctx *pipeline.StepContext, file string) (viaLFS bool, err error) {
	info, err := os.Lstat(filepath.Join(sctx.WorkDir, filepath.FromSlash(file)))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check file size: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() <= maxPipelineFileBytes {
		return false, nil
	}
	if fileOverLimitAt(sctx, "HEAD", file) {
		return false, nil
	}
	lfs, err := storedThroughLFS(sctx, file)
	if err != nil {
		return false, fmt.Errorf("check file size: %w", err)
	}
	if lfs {
		return true, nil
	}
	return false, largeFileRefusal(file, info.Size())
}

// stageAllWithLFS stages everything while requiring the LFS filter to succeed.
// Git otherwise stores the full content when an optional filter fails.
func stageAllWithLFS(sctx *pipeline.StepContext, largeFile string) error {
	if _, err := stepGitRun(sctx, "-c", "filter.lfs.required=true", "add", "-A"); err != nil {
		return &pipeline.ProtectedPathError{
			Path:   largeFile,
			Reason: fmt.Sprintf("%q is over the %d MiB limit and Git LFS could not store it as a pointer; fix Git LFS or remove the file before retrying: %v", largeFile, maxPipelineFileBytes/(1024*1024), err),
		}
	}
	return nil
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
// and later deleted still ships in the branch history. A commit is at fault only
// for a file it brought over the limit: not one its parent already carried, and
// not one the author already had at anchor.
func refuseLargeAgentCommits(sctx *pipeline.StepContext, anchor string, commits []string) error {
	for _, sha := range commits {
		tree, err := stepGitRunRaw(sctx, "ls-tree", "-r", "-l", "-z", "--full-tree", sha)
		if err != nil {
			return fmt.Errorf("check agent commit file sizes: %w", err)
		}
		for _, entry := range strings.Split(strings.TrimSuffix(tree, "\x00"), "\x00") {
			meta, file, ok := strings.Cut(entry, "\t")
			fields := strings.Fields(meta)
			if entry == "" || ok && len(fields) == 4 && fields[3] == "-" {
				continue
			}
			if !ok || len(fields) != 4 {
				return fmt.Errorf("check agent commit file sizes: unexpected tree entry %q", entry)
			}
			size, err := strconv.ParseInt(fields[3], 10, 64)
			if err != nil {
				return fmt.Errorf("check agent commit file sizes: %w", err)
			}
			if size <= maxPipelineFileBytes || fileOverLimitAt(sctx, anchor, file) || fileOverLimitAt(sctx, sha+"^", file) {
				continue
			}
			refusal := largeFileRefusal(file, size)
			refusal.Committed = true
			return refusal
		}
	}
	return nil
}

// refuseLargeRebasedCommits checks agent commits after a rebase, where the
// recorded head is no longer an ancestor. Commits any remote-tracking branch
// already carries are the base's, not the agent's.
func refuseLargeRebasedCommits(sctx *pipeline.StepContext, anchor, head string) error {
	out, err := stepGitRun(sctx, "rev-list", "--reverse", head, "--not", anchor, "--remotes")
	if err != nil {
		return fmt.Errorf("check agent commit file sizes: %w", err)
	}
	return refuseLargeAgentCommits(sctx, anchor, strings.Fields(out))
}
