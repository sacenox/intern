package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

type HabitatManager struct {
	stateDir string
	reposDir string
	spaces   *SpaceManager
}

func newHabitatManager(stateDir, reposDir string, spaces *SpaceManager) *HabitatManager {
	return &HabitatManager{
		stateDir: stateDir,
		reposDir: reposDir,
		spaces:   spaces,
	}
}

func (h *HabitatManager) WorktreesRoot() string {
	return filepath.Join(h.stateDir, "worktrees")
}

func (h *HabitatManager) ScratchRoot() string {
	return filepath.Join(h.stateDir, "scratch")
}

func sanitizeSlug(raw string, maxLen int) string {
	if maxLen <= 0 {
		maxLen = 32
	}
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
		if b.Len() >= maxLen {
			break
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "task"
	}
	return out
}

// ValidateProjectRepo verifies project is a single clean directory name directly under
// reposDir and points to a valid git repository.
func (h *HabitatManager) ValidateProjectRepo(project string) (string, error) {
	project = strings.TrimSpace(project)
	if project == "" {
		return "", errors.New("project name is empty")
	}
	if strings.ContainsRune(project, 0) || strings.ContainsAny(project, `/\`) || project == "." || project == ".." {
		return "", fmt.Errorf("invalid project name %q: must be a repository directory directly under repos_dir", project)
	}
	if strings.TrimSpace(h.reposDir) == "" {
		return "", errors.New("repos_dir is not configured; omit project to create a scratch worker")
	}
	repoPath := filepath.Join(h.reposDir, project)
	st, err := os.Stat(repoPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("project %q not found under repos_dir", project)
		}
		return "", fmt.Errorf("stat project %q: %w", project, err)
	}
	if !st.IsDir() {
		return "", fmt.Errorf("project %q is not a directory", project)
	}
	if _, err := runGit(repoPath, "rev-parse", "--git-dir"); err != nil {
		return "", fmt.Errorf("project %q is not a git repository: %w", project, err)
	}
	return repoPath, nil
}

// CreateRepoWorktree creates an isolated git worktree under <state_dir>/worktrees/<worker_id>
// on branch intern/<worker_id>-<slug> from the repo's default branch/HEAD without touching
// the primary checkout in repos_dir.
func (h *HabitatManager) CreateRepoWorktree(workerID, project, title string) (worktreePath string, branch string, err error) {
	repoPath, err := h.ValidateProjectRepo(project)
	if err != nil {
		return "", "", err
	}
	baseRef, err := resolveGitBaseRef(repoPath)
	if err != nil {
		return "", "", fmt.Errorf("project %q has no usable base commit: %w", project, err)
	}
	if err := os.MkdirAll(h.WorktreesRoot(), 0o700); err != nil {
		return "", "", fmt.Errorf("create worktrees root: %w", err)
	}
	worktreePath = filepath.Join(h.WorktreesRoot(), workerID)
	branch = fmt.Sprintf("intern/%s-%s", workerID, sanitizeSlug(title, 32))
	if _, err := runGit(repoPath, "worktree", "add", "-b", branch, worktreePath, baseRef); err != nil {
		return "", "", fmt.Errorf("git worktree add for %s: %w", project, err)
	}
	return worktreePath, branch, nil
}

func resolveGitBaseRef(repoPath string) (string, error) {
	// Prefer origin/HEAD if present, otherwise current HEAD.
	if out, err := runGit(repoPath, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"); err == nil {
		ref := strings.TrimSpace(out)
		if ref != "" {
			if _, verr := runGit(repoPath, "rev-parse", "--verify", ref); verr == nil {
				return ref, nil
			}
		}
	}
	if _, err := runGit(repoPath, "rev-parse", "--verify", "HEAD"); err != nil {
		return "", err
	}
	return "HEAD", nil
}

// CreateScratchDir creates an isolated empty working directory under <state_dir>/scratch/<worker_id>.
func (h *HabitatManager) CreateScratchDir(workerID string) (string, error) {
	if err := os.MkdirAll(h.ScratchRoot(), 0o700); err != nil {
		return "", fmt.Errorf("create scratch root: %w", err)
	}
	dir := filepath.Join(h.ScratchRoot(), workerID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create scratch dir %s: %w", dir, err)
	}
	return dir, nil
}

// CopySpaceFilesToWorker copies specified relative files from <space_dir>/files/ into
// <workerCwd>/.space-inputs/<rel> without following symlinks.
func (h *HabitatManager) CopySpaceFilesToWorker(spaceID, workerCwd string, files []string) ([]string, error) {
	if len(files) == 0 {
		return nil, nil
	}
	if h.spaces == nil {
		return nil, errors.New("space manager unavailable")
	}
	inputsRoot := filepath.Join(workerCwd, ".space-inputs")
	if err := os.MkdirAll(inputsRoot, 0o700); err != nil {
		return nil, fmt.Errorf("create .space-inputs: %w", err)
	}
	var copied []string
	seen := map[string]bool{}
	for _, rawRel := range files {
		srcPath, normRel, err := h.spaces.ResolveSpaceFile(spaceID, rawRel, false)
		if err != nil {
			return nil, fmt.Errorf("space file %q: %w", rawRel, err)
		}
		if seen[normRel] {
			continue
		}
		seen[normRel] = true
		data, err := readNoFollow(srcPath)
		if err != nil {
			return nil, fmt.Errorf("read space file %q: %w", normRel, err)
		}
		dstPath := filepath.Join(inputsRoot, filepath.FromSlash(normRel))
		if !isPathWithinDir(dstPath, inputsRoot) {
			return nil, fmt.Errorf("destination %q escapes .space-inputs", normRel)
		}
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
			return nil, fmt.Errorf("mkdir for %q: %w", normRel, err)
		}
		if err := writeNoFollowFile(dstPath, data, 0o600); err != nil {
			return nil, fmt.Errorf("write .space-inputs/%s: %w", normRel, err)
		}
		copied = append(copied, filepath.ToSlash(filepath.Join(".space-inputs", normRel)))
	}
	return copied, nil
}

func writeNoFollowFile(path string, data []byte, perm os.FileMode) error {
	if st, err := os.Lstat(path); err == nil && st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to write through symlink %s", path)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW, perm)
	if err != nil {
		return err
	}
	_, werr := io.Copy(f, bytes.NewReader(data))
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

// CleanupHabitat safely removes a worker's git worktree or scratch directory on archive.
func (h *HabitatManager) CleanupHabitat(project, habitatPath string) error {
	habitatPath = strings.TrimSpace(habitatPath)
	if habitatPath == "" {
		return nil
	}
	absPath, err := filepath.Abs(habitatPath)
	if err != nil {
		return err
	}
	inWorktrees := isPathWithinDir(absPath, h.WorktreesRoot()) && absPath != filepath.Clean(h.WorktreesRoot())
	inScratch := isPathWithinDir(absPath, h.ScratchRoot()) && absPath != filepath.Clean(h.ScratchRoot())
	if !inWorktrees && !inScratch {
		return fmt.Errorf("refusing to clean habitat path %q outside intern state dir", habitatPath)
	}
	if inWorktrees && project != "" {
		if repoPath, err := h.ValidateProjectRepo(project); err == nil {
			if _, rmErr := runGit(repoPath, "worktree", "remove", "--force", absPath); rmErr != nil {
				_ = os.RemoveAll(absPath)
				_, _ = runGit(repoPath, "worktree", "prune")
			}
			return nil
		}
	}
	return os.RemoveAll(absPath)
}

// ChangedFilesInWorktree lists uncommitted and branch-committed files in a git worktree.
func ChangedFilesInWorktree(worktreePath string) []string {
	if strings.TrimSpace(worktreePath) == "" {
		return nil
	}
	if _, err := os.Stat(worktreePath); err != nil {
		return nil
	}
	seen := map[string]struct{}{}
	addLine := func(p string) {
		p = strings.TrimSpace(p)
		if p != "" {
			seen[p] = struct{}{}
		}
	}
	if out, err := runGit(worktreePath, "status", "--porcelain"); err == nil {
		for _, line := range strings.Split(out, "\n") {
			if len(line) < 4 {
				continue
			}
			part := strings.TrimSpace(line[3:])
			if idx := strings.Index(part, " -> "); idx >= 0 {
				addLine(part[idx+4:])
			} else {
				addLine(part)
			}
		}
	}
	if out, err := runGit(worktreePath, "diff", "--name-only", "HEAD"); err == nil {
		for _, line := range strings.Split(out, "\n") {
			addLine(line)
		}
	}
	var out []string
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func isPathWithinDir(target, dir string) bool {
	absTarget, err1 := filepath.Abs(target)
	absDir, err2 := filepath.Abs(dir)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(absDir, absTarget)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func runGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return stdout.String(), nil
}
