package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"unicode/utf8"
)

const (
	MemorySoftWarnBytes   = 24 * 1024
	MemoryHardCapBytes    = 256 * 1024
	SpaceBriefMaxBytes    = 1024
	SpaceFileDefaultMax   = 64 * 1024
	SpaceFileHardMax      = 256 * 1024
	SpaceFileMaxOnDisk    = 8 * 1024 * 1024
	AgentsPersonaMaxBytes = 4096
)

type SpaceRenderOptions struct {
	WorkersEnabled bool
	PersonaText    string
}

type SpaceInfo struct {
	SpaceID     string `json:"spaceId"`
	ChannelID   int64  `json:"channelId"`
	ChannelName string `json:"channelName"`
	IsDM        bool   `json:"isDm"`
	Scope       string `json:"scope"`
	InputsRev   int64  `json:"inputsRev"`
}

type SpaceFileEntry struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

type SpaceFileMeta struct {
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	UpdatedAt int64  `json:"updatedAt"`
	ReadOnly  bool   `json:"readOnly"`
}

var ErrMemoryConflict = errors.New("MEMORY.md was modified since last read")

type SpaceManager struct {
	stateDir   string
	reposDir   string
	memLocksMu sync.Mutex
	memLocks   map[string]*sync.Mutex
}

func newSpaceManager(stateDir, reposDir string) *SpaceManager {
	return &SpaceManager{
		stateDir: stateDir,
		reposDir: reposDir,
		memLocks: map[string]*sync.Mutex{},
	}
}

func (sm *SpaceManager) memoryLock(spaceID string) *sync.Mutex {
	sm.memLocksMu.Lock()
	defer sm.memLocksMu.Unlock()
	if sm.memLocks == nil {
		sm.memLocks = map[string]*sync.Mutex{}
	}
	mu, ok := sm.memLocks[spaceID]
	if !ok {
		mu = &sync.Mutex{}
		sm.memLocks[spaceID] = mu
	}
	return mu
}

// SpaceIDForChannel returns a deterministic, filesystem-safe Space ID derived from channel ID.
func SpaceIDForChannel(channelID int64, isDM bool) string {
	if isDM {
		return fmt.Sprintf("dm-%d", channelID)
	}
	return fmt.Sprintf("ch-%d", channelID)
}

func (sm *SpaceManager) SpaceDir(spaceID string) string {
	return filepath.Join(sm.stateDir, "spaces", spaceID)
}

func (sm *SpaceManager) AgentsPath(spaceID string) string {
	return filepath.Join(sm.SpaceDir(spaceID), "AGENTS.md")
}

func (sm *SpaceManager) MemoryPath(spaceID string) string {
	return filepath.Join(sm.SpaceDir(spaceID), "MEMORY.md")
}

func (sm *SpaceManager) FilesDir(spaceID string) string {
	return filepath.Join(sm.SpaceDir(spaceID), "files")
}

// EnsureSpaceDir creates the Space directory layout and refreshes read-only AGENTS.md
// whenever its content changes. Returns (changed, contentHash, err).
func (sm *SpaceManager) EnsureSpaceDir(info SpaceInfo, repos []string, skills []SkillSummary) (bool, string, error) {
	return sm.EnsureSpaceDirWithOptions(info, repos, skills, SpaceRenderOptions{WorkersEnabled: true})
}

// EnsureSpaceDirWithOptions creates the Space directory layout and refreshes read-only AGENTS.md
// using the provided rendering options. Returns (changed, contentHash, err).
func (sm *SpaceManager) EnsureSpaceDirWithOptions(info SpaceInfo, repos []string, skills []SkillSummary, opts SpaceRenderOptions) (bool, string, error) {
	dir := sm.SpaceDir(info.SpaceID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, "", fmt.Errorf("create space dir %s: %w", dir, err)
	}
	filesDir := sm.FilesDir(info.SpaceID)
	if err := os.MkdirAll(filesDir, 0o700); err != nil {
		return false, "", fmt.Errorf("create space files dir %s: %w", filesDir, err)
	}
	memPath := sm.MemoryPath(info.SpaceID)
	if _, err := os.Lstat(memPath); errors.Is(err, os.ErrNotExist) {
		if err := atomicWriteFile(memPath, []byte("# Working Memory\n"), 0o600); err != nil {
			return false, "", fmt.Errorf("init MEMORY.md: %w", err)
		}
	}

	rendered := RenderSpaceAgentsMDWithOptions(info, repos, skills, opts)
	sum := sha256.Sum256([]byte(rendered))
	hash := hex.EncodeToString(sum[:])

	agentsPath := sm.AgentsPath(info.SpaceID)
	existing, err := os.ReadFile(agentsPath)
	if err == nil && string(existing) == rendered {
		// Ensure read-only mode even if previously modified.
		_ = os.Chmod(agentsPath, 0o444)
		return false, hash, nil
	}

	if err := atomicWriteFile(agentsPath, []byte(rendered), 0o444); err != nil {
		return false, "", fmt.Errorf("write AGENTS.md: %w", err)
	}
	return true, hash, nil
}

// DiscoverRepos lists direct git repository subdirectories under reposDir.
func DiscoverRepos(reposDir string) []string {
	reposDir = strings.TrimSpace(reposDir)
	if reposDir == "" {
		return nil
	}
	entries, err := os.ReadDir(reposDir)
	if err != nil {
		return nil
	}
	var repos []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if !e.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(reposDir, name, ".git")); err == nil {
			repos = append(repos, name)
		}
	}
	sort.Strings(repos)
	return repos
}

// CoordinatorContractHeader is the front-loaded dispatcher contract guaranteed to fit
// within the first 512 bytes of AGENTS.md and MCP instructions.
const CoordinatorContractHeader = `You are an intern Space Coordinator on irvc. Keep chat replies short, plain, and specific.
NEVER run shell commands or edit repository files directly—delegate all coding, git, and shell work to workers via worker_start / worker_send.
Parallel workers batch automatically: spawn them together, stay concise, and wait for the single wake update.
Reply via intern_reply (or intern_upload/intern_react). Use MEMORY.md for durable notes and files/ for reports. Never edit AGENTS.md (read-only).`

const coordinatorContractHeaderNoWorkers = `You are an intern Space Coordinator on irvc. Keep chat replies short, plain, and specific.
Reply via intern_reply (or intern_upload/intern_react). Use MEMORY.md for durable notes and files/ for reports. Never edit AGENTS.md (read-only).`

const coordinatorContractHeaderPersonaNoWorkers = `You are connected to irvc chat. Reply via intern_reply (or intern_upload/intern_react). Use space_context / space_memory_write for MEMORY.md and space_file_read / space_file_write for files/. Never edit AGENTS.md (read-only).`

func CoordinatorContractHeaderFor(workersEnabled, hasPersona bool) string {
	if workersEnabled {
		return CoordinatorContractHeader
	}
	if hasPersona {
		return coordinatorContractHeaderPersonaNoWorkers
	}
	return coordinatorContractHeaderNoWorkers
}

func RenderSpaceAgentsMD(info SpaceInfo, repos []string, skills []SkillSummary) string {
	return RenderSpaceAgentsMDWithOptions(info, repos, skills, SpaceRenderOptions{WorkersEnabled: true})
}

func RenderSpaceAgentsMDWithOptions(info SpaceInfo, repos []string, skills []SkillSummary, opts SpaceRenderOptions) string {
	persona := strings.TrimSpace(opts.PersonaText)
	var b strings.Builder
	b.WriteString(CoordinatorContractHeaderFor(opts.WorkersEnabled, persona != ""))
	b.WriteString("\n\n")
	if persona != "" {
		b.WriteString("## Persona\n")
		if len(persona) > AgentsPersonaMaxBytes {
			b.WriteString(strings.TrimSpace(truncateUTF8Bytes(persona, AgentsPersonaMaxBytes)))
			b.WriteString("\n... (truncated; full persona provided in system instructions)\n\n")
		} else {
			b.WriteString(persona)
			b.WriteString("\n\n")
		}
	}
	kind := "channel"
	if info.IsDM {
		kind = "DM"
	}
	fmt.Fprintf(&b, "## Space Scope\n- Space ID: `%s`\n- IRVC %s: `%s` (id=%d)\n- Privacy scope: `%s`\n",
		info.SpaceID, kind, info.ChannelName, info.ChannelID, info.Scope)
	if info.Scope == "shared" {
		b.WriteString("- Shared-channel privacy: NEVER include local machine paths, hostnames, login names, or private operational details in IRVC replies.\n")
	} else if !opts.WorkersEnabled && persona != "" {
		b.WriteString("- Private DM scope: never print or ask for INTERN_IRVC_TOKEN or secret tokens.\n")
	} else {
		b.WriteString("- Private DM scope: keep replies concise and never print or ask for INTERN_IRVC_TOKEN or secret tokens.\n")
	}
	if opts.WorkersEnabled {
		b.WriteString("\n## Available Repositories\n")
		if len(repos) == 0 {
			b.WriteString("- (No git repositories discovered in repos_dir; omit `project` in `worker_start` for scratch workers.)\n")
		} else {
			for _, r := range repos {
				fmt.Fprintf(&b, "- `%s`\n", r)
			}
		}
	}
	if skillsBlock := RenderSkillsIndex(skills); skillsBlock != "" {
		b.WriteByte('\n')
		b.WriteString(skillsBlock)
	}
	if opts.WorkersEnabled {
		b.WriteString(`
## Delegation & Space Tools
- Spawn workers with ` + "`worker_start(title, prompt, project?, files?)`" + `; iterate with ` + "`worker_send(worker, message, files?)`" + `.
- Inspect worker output on demand with ` + "`worker_read(worker, limit?, offset?)`" + `, ` + "`worker_list(include_archived?)`" + `, ` + "`worker_search(query?, file?)`" + `.
- Answer worker questions from MEMORY.md/context via ` + "`worker_answer(worker, question_id, answer)`" + `; escalate to the user via ` + "`intern_reply`" + ` only when human judgment is needed.
- Stop active workers with ` + "`worker_stop(worker)`" + ` and archive finished topics with ` + "`worker_archive(worker)`" + `.
- Maintain durable Space notes with ` + "`space_memory_write`" + ` (keep MEMORY.md compact; soft warning at 24 KB, hard cap 256 KB) and artifacts with ` + "`space_file_write`" + ` / ` + "`space_file_read`" + `.
- Autonomous wake turns that only dispatch/answer workers do not need an IRVC message.
`)
	} else {
		b.WriteString(`
## Space Tools
- Reply with ` + "`intern_reply`" + `, upload media with ` + "`intern_upload`" + `, or react with ` + "`intern_react`" + `.
- Maintain durable Space notes with ` + "`space_memory_write`" + ` (keep MEMORY.md compact; soft warning at 24 KB, hard cap 256 KB) and artifacts with ` + "`space_file_write`" + ` / ` + "`space_file_read`" + `.
`)
	}
	return b.String()
}

// RenderSpaceBrief produces a fixed-budget (<= 1024 bytes) header injected into worker prompts.
func RenderSpaceBrief(info SpaceInfo, files []SpaceFileEntry) string {
	kind := "channel"
	if info.IsDM {
		kind = "DM"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "SPACE BRIEF: id=%s irvc=%s(%q) scope=%s\n", info.SpaceID, kind, info.ChannelName, info.Scope)
	b.WriteString("Role: Delegated worker. Prompts arrive from the Space coordinator, NOT directly from the human.\n")
	b.WriteString("Use space_context / space_file_read to read MEMORY.md or files/ on demand. Use worker_ask if blocked.\n")
	if info.Scope == "shared" {
		b.WriteString("Privacy: scope=shared — avoid leaking local paths, hostnames, or secrets in summaries.\n")
	}
	if len(files) > 0 {
		b.WriteString("Space files/: ")
		for i, f := range files {
			entry := f.Path
			if i > 0 {
				entry = ", " + entry
			}
			if b.Len()+len(entry)+16 > SpaceBriefMaxBytes {
				b.WriteString(", ...")
				break
			}
			b.WriteString(entry)
		}
		b.WriteByte('\n')
	}
	out := b.String()
	if len(out) > SpaceBriefMaxBytes {
		out = truncateUTF8Bytes(out, SpaceBriefMaxBytes)
	}
	return out
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// sliceUTF8Page returns a UTF-8 rune-safe slice of raw starting at byte offset with at most limit bytes.
func sliceUTF8Page(raw []byte, offset, limit int) (content string, totalBytes int, truncated bool) {
	totalBytes = len(raw)
	if offset < 0 {
		offset = 0
	}
	if offset >= totalBytes {
		return "", totalBytes, false
	}
	// Advance offset forward to the next rune boundary if it landed mid-character.
	for offset < totalBytes && !utf8.RuneStart(raw[offset]) {
		offset++
	}
	if offset >= totalBytes {
		return "", totalBytes, false
	}
	if limit <= 0 {
		limit = SpaceFileDefaultMax
	}
	if limit > SpaceFileHardMax {
		limit = SpaceFileHardMax
	}
	end := offset + limit
	if end > totalBytes {
		end = totalBytes
	} else if end < totalBytes {
		// Step end backward to a rune boundary so we never split a multi-byte character.
		for end > offset && !utf8.RuneStart(raw[end]) {
			end--
		}
		if end == offset {
			// Limit was smaller than a single multi-byte rune; include one complete rune.
			_, sz := utf8.DecodeRune(raw[offset:])
			end = min(offset+sz, totalBytes)
		}
		truncated = end < totalBytes
	}
	return string(raw[offset:end]), totalBytes, truncated
}

// ReadMemory reads MEMORY.md with optional offset/limit pagination.
func (sm *SpaceManager) ReadMemory(spaceID string, offset, limit int) (content string, totalBytes int, truncated bool, warning string, err error) {
	mu := sm.memoryLock(spaceID)
	mu.Lock()
	defer mu.Unlock()

	p := sm.MemoryPath(spaceID)
	raw, err := readNoFollow(p, MemoryHardCapBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", 0, false, "", nil
		}
		return "", 0, false, "", err
	}
	totalBytes = len(raw)
	if totalBytes >= MemorySoftWarnBytes {
		warning = fmt.Sprintf("MEMORY.md is %d bytes (soft limit %d bytes, hard cap %d bytes); trim stale notes soon.",
			totalBytes, MemorySoftWarnBytes, MemoryHardCapBytes)
	}
	content, totalBytes, truncated = sliceUTF8Page(raw, offset, limit)
	return content, totalBytes, truncated, warning, nil
}

// WriteMemory writes or appends to MEMORY.md enforcing the 256 KB hard cap and 24 KB soft warning.
func (sm *SpaceManager) WriteMemory(spaceID, content, mode string) (totalBytes int, warning string, err error) {
	if !utf8.ValidString(content) {
		return 0, "", errors.New("MEMORY.md content must be valid UTF-8")
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "replace"
	}
	if mode != "replace" && mode != "append" {
		return 0, "", fmt.Errorf("invalid mode %q: use \"replace\" or \"append\"", mode)
	}
	mu := sm.memoryLock(spaceID)
	mu.Lock()
	defer mu.Unlock()

	if err := os.MkdirAll(sm.SpaceDir(spaceID), 0o700); err != nil {
		return 0, "", err
	}
	p := sm.MemoryPath(spaceID)
	var finalBytes []byte
	if mode == "append" {
		existing, rerr := readNoFollow(p, MemoryHardCapBytes)
		if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return 0, "", rerr
		}
		if len(existing) > 0 && existing[len(existing)-1] != '\n' && len(content) > 0 && content[0] != '\n' {
			existing = append(existing, '\n')
		}
		finalBytes = append(existing, []byte(content)...)
	} else {
		finalBytes = []byte(content)
	}
	if len(finalBytes) > MemoryHardCapBytes {
		return 0, "", fmt.Errorf("MEMORY.md exceeds hard cap of %d bytes (%d bytes); trim content before saving",
			MemoryHardCapBytes, len(finalBytes))
	}
	if err := atomicWriteFile(p, finalBytes, 0o600); err != nil {
		return 0, "", err
	}
	totalBytes = len(finalBytes)
	if totalBytes >= MemorySoftWarnBytes {
		warning = fmt.Sprintf("MEMORY.md is now %d bytes (soft limit %d bytes, hard cap %d bytes); consider trimming stale notes.",
			totalBytes, MemorySoftWarnBytes, MemoryHardCapBytes)
	}
	return totalBytes, warning, nil
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (sm *SpaceManager) MemoryStat(spaceID string) (sizeBytes int64, updatedAt int64, err error) {
	p := sm.MemoryPath(spaceID)
	st, err := os.Lstat(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, 0, nil
		}
		return 0, 0, err
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return 0, 0, errors.New("MEMORY.md is not a regular file")
	}
	return st.Size(), st.ModTime().Unix(), nil
}

// ReadMemoryFull reads all of MEMORY.md safely and returns its sha256 hash and metadata.
func (sm *SpaceManager) ReadMemoryFull(spaceID string) (content, hash string, sizeBytes int64, updatedAt int64, warning string, err error) {
	mu := sm.memoryLock(spaceID)
	mu.Lock()
	defer mu.Unlock()

	p := sm.MemoryPath(spaceID)
	st, statErr := os.Lstat(p)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return "", sha256HexBytes(nil), 0, 0, "", nil
		}
		return "", "", 0, 0, "", statErr
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return "", "", 0, 0, "", errors.New("MEMORY.md is not a regular file")
	}
	raw, err := readNoFollow(p, MemoryHardCapBytes)
	if err != nil {
		return "", "", 0, 0, "", err
	}
	sizeBytes = int64(len(raw))
	updatedAt = st.ModTime().Unix()
	if sizeBytes >= MemorySoftWarnBytes {
		warning = fmt.Sprintf("MEMORY.md is %d bytes (soft limit %d bytes, hard cap %d bytes); trim stale notes soon.",
			sizeBytes, MemorySoftWarnBytes, MemoryHardCapBytes)
	}
	return string(raw), sha256HexBytes(raw), sizeBytes, updatedAt, warning, nil
}

// WriteMemoryChecked writes MEMORY.md with optional optimistic concurrency via expectedHash.
func (sm *SpaceManager) WriteMemoryChecked(spaceID, content, expectedHash string) (newHash string, totalBytes int, updatedAt int64, warning string, err error) {
	if !utf8.ValidString(content) {
		return "", 0, 0, "", errors.New("MEMORY.md content must be valid UTF-8")
	}
	if len(content) > MemoryHardCapBytes {
		return "", 0, 0, "", fmt.Errorf("MEMORY.md exceeds hard cap of %d bytes (%d bytes); trim content before saving",
			MemoryHardCapBytes, len(content))
	}
	mu := sm.memoryLock(spaceID)
	mu.Lock()
	defer mu.Unlock()

	if err := os.MkdirAll(sm.SpaceDir(spaceID), 0o700); err != nil {
		return "", 0, 0, "", err
	}
	p := sm.MemoryPath(spaceID)
	if expectedHash != "" {
		existing, rerr := readNoFollow(p, MemoryHardCapBytes)
		if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return "", 0, 0, "", rerr
		}
		curHash := sha256HexBytes(existing)
		if !strings.EqualFold(strings.TrimSpace(expectedHash), curHash) {
			return curHash, len(existing), 0, "", ErrMemoryConflict
		}
	}
	raw := []byte(content)
	if err := atomicWriteFile(p, raw, 0o600); err != nil {
		return "", 0, 0, "", err
	}
	if st, statErr := os.Lstat(p); statErr == nil {
		updatedAt = st.ModTime().Unix()
	}
	totalBytes = len(raw)
	if totalBytes >= MemorySoftWarnBytes {
		warning = fmt.Sprintf("MEMORY.md is now %d bytes (soft limit %d bytes, hard cap %d bytes); consider trimming stale notes.",
			totalBytes, MemorySoftWarnBytes, MemoryHardCapBytes)
	}
	return sha256HexBytes(raw), totalBytes, updatedAt, warning, nil
}

// ReadAgentsMD reads the auto-generated read-only AGENTS.md safely without following symlinks.
func (sm *SpaceManager) ReadAgentsMD(spaceID string) (content string, sizeBytes int64, updatedAt int64, err error) {
	p := sm.AgentsPath(spaceID)
	st, err := os.Lstat(p)
	if err != nil {
		return "", 0, 0, err
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return "", 0, 0, errors.New("AGENTS.md is not a regular file")
	}
	raw, err := readNoFollow(p, SpaceFileMaxOnDisk)
	if err != nil {
		return "", 0, 0, err
	}
	return string(raw), int64(len(raw)), st.ModTime().Unix(), nil
}

// ListSpaceFilesMeta returns AGENTS.md (readOnly=true) followed by symlink-free files in files/.
func (sm *SpaceManager) ListSpaceFilesMeta(spaceID string) ([]SpaceFileMeta, error) {
	var out []SpaceFileMeta
	if st, err := os.Lstat(sm.AgentsPath(spaceID)); err == nil && st.Mode()&os.ModeSymlink == 0 && st.Mode().IsRegular() {
		out = append(out, SpaceFileMeta{
			Name:      "AGENTS.md",
			Size:      st.Size(),
			UpdatedAt: st.ModTime().Unix(),
			ReadOnly:  true,
		})
	}
	root := sm.FilesDir(spaceID)
	if st, err := os.Lstat(root); err == nil && st.Mode()&os.ModeSymlink == 0 && st.IsDir() {
		var files []SpaceFileMeta
		var walk func(dir, prefix string) error
		walk = func(dir, prefix string) error {
			entries, err := os.ReadDir(dir)
			if err != nil {
				return err
			}
			for _, e := range entries {
				name := e.Name()
				if strings.HasPrefix(name, ".tmp-") {
					continue
				}
				full := filepath.Join(dir, name)
				fst, err := os.Lstat(full)
				if err != nil || fst.Mode()&os.ModeSymlink != 0 {
					continue
				}
				rel := name
				if prefix != "" {
					rel = prefix + "/" + name
				}
				if fst.IsDir() {
					if err := walk(full, rel); err != nil {
						return err
					}
					continue
				}
				if fst.Mode().IsRegular() {
					files = append(files, SpaceFileMeta{
						Name:      rel,
						Size:      fst.Size(),
						UpdatedAt: fst.ModTime().Unix(),
						ReadOnly:  false,
					})
				}
			}
			return nil
		}
		if err := walk(root, ""); err != nil {
			return nil, err
		}
		sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
		out = append(out, files...)
	}
	return out, nil
}

// ValidateRelativeSpacePath validates a relative path inside a Space's files/ folder.
func ValidateRelativeSpacePath(rel string) (string, error) {
	if strings.ContainsRune(rel, 0) {
		return "", errors.New("path contains NUL byte")
	}
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return "", errors.New("path is required")
	}
	if filepath.IsAbs(rel) || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, `\`) {
		return "", fmt.Errorf("path %q must be relative to files/", rel)
	}
	cleaned := filepath.Clean(rel)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes files/", rel)
	}
	return cleaned, nil
}

// ResolveSpaceFile safely resolves rel inside <space_dir>/files/ rejecting any symlink component.
func (sm *SpaceManager) ResolveSpaceFile(spaceID, rel string, allowMissingLeaf bool) (string, string, error) {
	cleaned, err := ValidateRelativeSpacePath(rel)
	if err != nil {
		return "", "", err
	}
	root := sm.FilesDir(spaceID)
	info, err := os.Lstat(root)
	if err != nil {
		return "", "", fmt.Errorf("space files dir: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", "", errors.New("space files root is not a real directory")
	}
	parts := strings.Split(cleaned, string(filepath.Separator))
	cur := root
	for i, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", "", fmt.Errorf("invalid path component in %q", rel)
		}
		cur = filepath.Join(cur, part)
		st, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) && allowMissingLeaf {
				continue
			}
			return "", "", err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return "", "", fmt.Errorf("symlink not allowed in space files/: %q", rel)
		}
		isLast := i == len(parts)-1
		if !isLast && !st.IsDir() {
			return "", "", fmt.Errorf("path component %q is not a directory", part)
		}
		if isLast && st.IsDir() {
			return "", "", fmt.Errorf("path %q is a directory, not a file", rel)
		}
	}
	return cur, filepath.ToSlash(cleaned), nil
}

func (sm *SpaceManager) ListSpaceFiles(spaceID string) ([]SpaceFileEntry, error) {
	root := sm.FilesDir(spaceID)
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var out []SpaceFileEntry
	var walk func(dir, prefix string) error
	walk = func(dir, prefix string) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			name := e.Name()
			if strings.HasPrefix(name, ".tmp-") {
				continue
			}
			full := filepath.Join(dir, name)
			st, err := os.Lstat(full)
			if err != nil {
				continue
			}
			if st.Mode()&os.ModeSymlink != 0 {
				continue
			}
			rel := name
			if prefix != "" {
				rel = prefix + "/" + name
			}
			if st.IsDir() {
				if err := walk(full, rel); err != nil {
					return err
				}
				continue
			}
			if st.Mode().IsRegular() {
				out = append(out, SpaceFileEntry{Path: rel, Size: st.Size()})
			}
		}
		return nil
	}
	if err := walk(root, ""); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func (sm *SpaceManager) ReadSpaceFile(spaceID, rel string, offset, limit int) (content string, totalBytes int, truncated bool, err error) {
	full, _, err := sm.ResolveSpaceFile(spaceID, rel, false)
	if err != nil {
		return "", 0, false, err
	}
	raw, err := readNoFollow(full, SpaceFileMaxOnDisk)
	if err != nil {
		return "", 0, false, err
	}
	if !utf8.Valid(raw) {
		return "", 0, false, fmt.Errorf("file %q is not valid UTF-8 text", rel)
	}
	content, totalBytes, truncated = sliceUTF8Page(raw, offset, limit)
	return content, totalBytes, truncated, nil
}

func (sm *SpaceManager) WriteSpaceFile(spaceID, rel, content string) (string, int, error) {
	if !utf8.ValidString(content) {
		return "", 0, errors.New("file content must be valid UTF-8")
	}
	if err := os.MkdirAll(sm.FilesDir(spaceID), 0o700); err != nil {
		return "", 0, err
	}
	full, normRel, err := sm.ResolveSpaceFile(spaceID, rel, true)
	if err != nil {
		return "", 0, err
	}
	parent := filepath.Dir(full)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", 0, err
	}
	// Re-verify parent chain contains no symlinks after MkdirAll.
	if _, _, err := sm.ResolveSpaceFile(spaceID, rel, true); err != nil {
		return "", 0, err
	}
	if err := atomicWriteFile(full, []byte(content), 0o600); err != nil {
		return "", 0, err
	}
	return normRel, len(content), nil
}

func readNoFollow(path string, maxBytes int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if maxBytes <= 0 {
		maxBytes = SpaceFileMaxOnDisk
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file %s exceeds maximum readable size of %d bytes", filepath.Base(path), maxBytes)
	}
	return data, nil
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := func() { _ = os.Remove(tmp) }
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		cleanup()
		return err
	}
	return nil
}
