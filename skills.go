package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unicode/utf8"
)

const (
	SkillFileMaxBytes    = 256 * 1024
	SkillDescMaxBytes    = 200
	SkillsPromptMaxBytes = 2048
)

var errSkillNotFound = errors.New("skill not found")

type SkillSummary struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Files       []string `json:"files"`
}

type discoveredSkill struct {
	Summary SkillSummary
	Dir     string // resolved absolute real directory path; never exposed externally
}

type SkillManager struct {
	dirs   []string
	logger *log.Logger

	warnMu sync.Mutex
	warned map[string]string
}

func newSkillManager(dirs []string, logger *log.Logger) *SkillManager {
	cleaned := normalizeSkillDirs(dirs)
	return &SkillManager{
		dirs:   cleaned,
		logger: logger,
		warned: map[string]string{},
	}
}

func normalizeSkillDirs(dirs []string) []string {
	var out []string
	for _, raw := range dirs {
		p := expandUserPath(raw)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func expandUserPath(raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" {
		return ""
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func (sm *SkillManager) warnOnce(key, msg string) {
	if sm == nil || sm.logger == nil {
		return
	}
	sm.warnMu.Lock()
	if sm.warned == nil {
		sm.warned = map[string]string{}
	}
	prev := sm.warned[key]
	if prev != msg {
		sm.warned[key] = msg
		sm.warnMu.Unlock()
		sm.logger.Printf("skills warning: %s", msg)
		return
	}
	sm.warnMu.Unlock()
}

func (sm *SkillManager) clearWarning(key string) {
	if sm == nil {
		return
	}
	sm.warnMu.Lock()
	delete(sm.warned, key)
	sm.warnMu.Unlock()
}

// Discover scans configured skill_dirs fresh from disk.
// First configured directory wins on skill name collision; output is sorted by skill name.
func (sm *SkillManager) Discover() []discoveredSkill {
	if sm == nil || len(sm.dirs) == 0 {
		return nil
	}
	seen := map[string]struct{}{}
	var out []discoveredSkill

	addSkill := func(skillDir, fallbackName string) {
		raw, err := readSkillFileSafe(skillDir, "SKILL.md")
		if err != nil {
			sm.warnOnce(skillDir, fmt.Sprintf("skipping skill in %s: %v", fallbackName, err))
			return
		}
		sm.clearWarning(skillDir)
		name, desc := parseSkillFrontmatter(raw)
		name = strings.TrimSpace(name)
		if name == "" {
			name = fallbackName
		}
		if name == "" {
			return
		}
		if _, dup := seen[name]; dup {
			return
		}
		seen[name] = struct{}{}
		files := listSkillHelperFiles(skillDir)
		out = append(out, discoveredSkill{
			Summary: SkillSummary{
				Name:        name,
				Description: desc,
				Files:       files,
			},
			Dir: skillDir,
		})
	}

	for _, rawDir := range sm.dirs {
		dir := expandUserPath(rawDir)
		if dir == "" {
			continue
		}
		absDir, err := filepath.Abs(dir)
		if err != nil {
			sm.warnOnce(rawDir, fmt.Sprintf("invalid skill_dir %q: %v", rawDir, err))
			continue
		}
		realDir, err := filepath.EvalSymlinks(absDir)
		if err != nil {
			sm.warnOnce(rawDir, fmt.Sprintf("skill_dir %q unavailable: %v", rawDir, err))
			continue
		}
		st, err := os.Stat(realDir)
		if err != nil {
			sm.warnOnce(rawDir, fmt.Sprintf("skill_dir %q unreadable: %v", rawDir, err))
			continue
		}
		if !st.IsDir() {
			sm.warnOnce(rawDir, fmt.Sprintf("skill_dir %q is not a directory", rawDir))
			continue
		}

		// If <dir>/SKILL.md exists directly, load it as a single skill.
		directSkillMD := filepath.Join(realDir, "SKILL.md")
		if dst, err := os.Lstat(directSkillMD); err == nil {
			if dst.Mode()&os.ModeSymlink != 0 || !dst.Mode().IsRegular() {
				sm.warnOnce(rawDir, fmt.Sprintf("skill_dir %q has non-regular or symlinked SKILL.md", rawDir))
				continue
			}
			sm.clearWarning(rawDir)
			addSkill(realDir, filepath.Base(absDir))
			continue
		}

		// Otherwise scan immediate subdirectories <dir>/<entry>/SKILL.md.
		entries, err := os.ReadDir(realDir)
		if err != nil {
			sm.warnOnce(rawDir, fmt.Sprintf("cannot read skill_dir %q: %v", rawDir, err))
			continue
		}
		sm.clearWarning(rawDir)
		for _, e := range entries {
			entryName := e.Name()
			if strings.HasPrefix(entryName, ".") {
				continue
			}
			subDir := filepath.Join(realDir, entryName)
			subSt, err := os.Lstat(subDir)
			if err != nil || subSt.Mode()&os.ModeSymlink != 0 || !subSt.IsDir() {
				continue
			}
			mdPath := filepath.Join(subDir, "SKILL.md")
			mdSt, err := os.Lstat(mdPath)
			if err != nil || mdSt.Mode()&os.ModeSymlink != 0 || !mdSt.Mode().IsRegular() {
				continue
			}
			addSkill(subDir, entryName)
		}
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].Summary.Name < out[j].Summary.Name
	})
	return out
}

// List returns public metadata for all discovered skills without any host filesystem paths.
func (sm *SkillManager) List() []SkillSummary {
	discovered := sm.Discover()
	out := make([]SkillSummary, 0, len(discovered))
	for _, s := range discovered {
		out = append(out, s.Summary)
	}
	return out
}

// Load reads SKILL.md (when relFile is empty) or a validated relative helper file within the
// named skill's directory. Errors never expose host filesystem paths.
func (sm *SkillManager) Load(name, relFile string) (content string, normFile string, err error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", "", errors.New("skill name is required")
	}
	target := strings.TrimSpace(relFile)
	if target == "" {
		target = "SKILL.md"
	}
	parts, normRel, err := validateSkillRelativePath(target)
	if err != nil {
		return "", "", err
	}

	discovered := sm.Discover()
	var skillDir string
	for _, s := range discovered {
		if s.Summary.Name == name {
			skillDir = s.Dir
			break
		}
	}
	if skillDir == "" {
		return "", "", fmt.Errorf("%w: %q", errSkillNotFound, name)
	}

	text, err := readSkillFileSafeParts(skillDir, name, parts, normRel)
	if err != nil {
		return "", "", err
	}
	return text, normRel, nil
}

func validateSkillRelativePath(rel string) ([]string, string, error) {
	if strings.ContainsRune(rel, 0) {
		return nil, "", errors.New("skill file path contains NUL byte")
	}
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return nil, "", errors.New("skill file path is required")
	}
	if filepath.IsAbs(rel) || strings.HasPrefix(rel, "/") || strings.ContainsRune(rel, '\\') {
		return nil, "", fmt.Errorf("skill file path %q must be a relative POSIX path", rel)
	}
	rawParts := strings.Split(rel, "/")
	parts := make([]string, 0, len(rawParts))
	for _, part := range rawParts {
		if part == "" || part == "." || part == ".." {
			return nil, "", fmt.Errorf("invalid path component in %q", rel)
		}
		if strings.HasPrefix(part, ".") {
			return nil, "", fmt.Errorf("hidden file path %q is not allowed", rel)
		}
		parts = append(parts, part)
	}
	return parts, strings.Join(parts, "/"), nil
}

func readSkillFileSafe(realSkillDir, rel string) (string, error) {
	parts, normRel, err := validateSkillRelativePath(rel)
	if err != nil {
		return "", err
	}
	return readSkillFileSafeParts(realSkillDir, filepath.Base(realSkillDir), parts, normRel)
}

func readSkillFileSafeParts(realSkillDir, skillName string, parts []string, normRel string) (string, error) {
	rootSt, err := os.Lstat(realSkillDir)
	if err != nil || rootSt.Mode()&os.ModeSymlink != 0 || !rootSt.IsDir() {
		return "", fmt.Errorf("skill %q directory is unavailable", skillName)
	}

	cur := realSkillDir
	var leafLstat os.FileInfo
	for i, part := range parts {
		cur = filepath.Join(cur, part)
		st, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("file %q not found in skill %q", normRel, skillName)
			}
			return "", fmt.Errorf("cannot access file %q in skill %q", normRel, skillName)
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("symlink not allowed in skill %q: %q", skillName, normRel)
		}
		isLast := i == len(parts)-1
		if !isLast {
			if !st.IsDir() {
				return "", fmt.Errorf("invalid directory component in %q for skill %q", normRel, skillName)
			}
			continue
		}
		if !st.Mode().IsRegular() {
			return "", fmt.Errorf("file %q in skill %q is not a regular file", normRel, skillName)
		}
		leafLstat = st
	}

	if !isPathWithinDir(cur, realSkillDir) {
		return "", fmt.Errorf("file %q escapes skill %q directory", normRel, skillName)
	}

	f, err := os.OpenFile(cur, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return "", fmt.Errorf("symlink not allowed in skill %q: %q", skillName, normRel)
		}
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("file %q not found in skill %q", normRel, skillName)
		}
		return "", fmt.Errorf("cannot open file %q in skill %q", normRel, skillName)
	}
	defer f.Close()

	fst, err := f.Stat()
	if err != nil || !fst.Mode().IsRegular() || !os.SameFile(leafLstat, fst) {
		return "", fmt.Errorf("file %q in skill %q is not a valid regular file", normRel, skillName)
	}

	data, err := io.ReadAll(io.LimitReader(f, SkillFileMaxBytes+1))
	if err != nil {
		return "", fmt.Errorf("cannot read file %q in skill %q", normRel, skillName)
	}
	if len(data) > SkillFileMaxBytes {
		return "", fmt.Errorf("file %q in skill %q exceeds maximum size of %d bytes", normRel, skillName, SkillFileMaxBytes)
	}
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return "", fmt.Errorf("file %q in skill %q is binary or not valid UTF-8 text", normRel, skillName)
	}
	return string(data), nil
}

func listSkillHelperFiles(realSkillDir string) []string {
	out := []string{}
	var walk func(dir, prefix string)
	walk = func(dir, prefix string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			name := e.Name()
			if strings.HasPrefix(name, ".") {
				continue
			}
			full := filepath.Join(dir, name)
			st, err := os.Lstat(full)
			if err != nil || st.Mode()&os.ModeSymlink != 0 {
				continue
			}
			rel := name
			if prefix != "" {
				rel = prefix + "/" + name
			}
			if st.IsDir() {
				walk(full, rel)
				continue
			}
			if rel == "SKILL.md" {
				continue
			}
			if st.Mode().IsRegular() {
				out = append(out, rel)
			}
		}
	}
	walk(realSkillDir, "")
	sort.Strings(out)
	return out
}

// RenderSkillsIndex renders a compact progressive-disclosure skills block suitable for
// coordinator AGENTS.md and worker prompt headers. Returns "" when no skills exist.
func RenderSkillsIndex(skills []SkillSummary) string {
	if len(skills) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Available skills\n")
	b.WriteString("If a skill is relevant to the task, call `skill_load` with its name before proceeding.\n")

	for i, s := range skills {
		desc := collapseSpaces(s.Description)
		if len(desc) > SkillDescMaxBytes {
			desc = strings.TrimSpace(truncateUTF8Bytes(desc, SkillDescMaxBytes-3)) + "..."
		}
		var line string
		if desc != "" {
			line = fmt.Sprintf("- %s: %s\n", s.Name, desc)
		} else {
			line = fmt.Sprintf("- %s\n", s.Name)
		}
		footerReserve := 64
		if i == len(skills)-1 {
			footerReserve = 0
		}
		if b.Len()+len(line)+footerReserve > SkillsPromptMaxBytes {
			fmt.Fprintf(&b, "- ... (%d more; call `skill_list` to see all %d skills)\n", len(skills)-i, len(skills))
			break
		}
		b.WriteString(line)
	}
	out := b.String()
	if len(out) > SkillsPromptMaxBytes {
		out = truncateUTF8Bytes(out, SkillsPromptMaxBytes)
	}
	return out
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// parseSkillFrontmatter parses top-level `name` and `description` keys from YAML frontmatter
// (`--- ... ---`) using pure Go stdlib. Supports single-line plain, single/double-quoted,
// multiline plain continuation, and YAML block scalars (>, >-, >+, |, |-, |+).
func parseSkillFrontmatter(content string) (name, description string) {
	content = strings.TrimPrefix(content, "\xef\xbb\xbf")
	content = strings.ReplaceAll(content, "\r\n", "\n")
	content = strings.ReplaceAll(content, "\r", "\n")

	lines := strings.Split(content, "\n")
	if len(lines) == 0 || strings.TrimRight(lines[0], " \t") != "---" {
		return "", ""
	}
	endIdx := -1
	for i := 1; i < len(lines); i++ {
		trimmed := strings.TrimRight(lines[i], " \t")
		if trimmed == "---" || trimmed == "..." {
			endIdx = i
			break
		}
	}
	if endIdx == -1 {
		return "", ""
	}

	fmLines := lines[1:endIdx]
	for i := 0; i < len(fmLines); {
		line := fmLines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			i++
			continue
		}
		// Only parse top-level keys (column 0).
		if line[0] == ' ' || line[0] == '\t' {
			i++
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			i++
			continue
		}
		key := strings.ToLower(strings.TrimSpace(line[:colon]))
		rest := strings.TrimLeft(line[colon+1:], " \t")

		if key != "name" && key != "description" {
			i++
			continue
		}

		val, nextIdx := parseYAMLScalarValue(fmLines, i, rest)
		i = nextIdx
		val = strings.TrimSpace(val)
		switch key {
		case "name":
			name = val
		case "description":
			description = val
		}
	}
	return name, description
}

func parseYAMLScalarValue(lines []string, startIdx int, rest string) (string, int) {
	if style, chomp, explicitIndent, ok := parseYAMLBlockHeader(rest); ok {
		return parseYAMLBlockScalar(lines, startIdx+1, style, chomp, explicitIndent)
	}
	if strings.HasPrefix(rest, `"`) {
		return parseYAMLDoubleQuoted(lines, startIdx, rest)
	}
	if strings.HasPrefix(rest, `'`) {
		return parseYAMLSingleQuoted(lines, startIdx, rest)
	}

	// Plain scalar (possibly multiline indented continuation).
	first := stripYAMLInlineComment(rest)
	var parts []string
	if first != "" {
		parts = append(parts, first)
	}
	idx := startIdx + 1
	for idx < len(lines) {
		ln := lines[idx]
		if strings.TrimSpace(ln) == "" {
			// Check if indented continuation follows after blank line.
			peek := idx + 1
			for peek < len(lines) && strings.TrimSpace(lines[peek]) == "" {
				peek++
			}
			if peek < len(lines) && isIndentedPlainContinuation(lines[peek]) {
				idx = peek
				continue
			}
			break
		}
		if !isIndentedPlainContinuation(ln) {
			break
		}
		part := stripYAMLInlineComment(strings.TrimSpace(ln))
		if part != "" {
			parts = append(parts, part)
		}
		idx++
	}
	return strings.Join(parts, " "), idx
}

func isIndentedPlainContinuation(line string) bool {
	if len(line) == 0 || (line[0] != ' ' && line[0] != '\t') {
		return false
	}
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "- ") {
		return false
	}
	return true
}

func parseYAMLBlockHeader(rest string) (style byte, chomp byte, indent int, ok bool) {
	s := stripYAMLInlineComment(rest)
	if len(s) == 0 || (s[0] != '>' && s[0] != '|') {
		return 0, 0, 0, false
	}
	style = s[0]
	for i := 1; i < len(s); i++ {
		c := s[i]
		switch {
		case (c == '-' || c == '+') && chomp == 0:
			chomp = c
		case c >= '1' && c <= '9' && indent == 0:
			indent = int(c - '0')
		default:
			return 0, 0, 0, false
		}
	}
	return style, chomp, indent, true
}

func parseYAMLBlockScalar(lines []string, startIdx int, style, chomp byte, explicitIndent int) (string, int) {
	type blockLine struct {
		blank   bool
		indent  int
		content string
	}
	var collected []blockLine
	blockIndent := explicitIndent
	idx := startIdx
	for idx < len(lines) {
		ln := lines[idx]
		if strings.TrimSpace(ln) == "" {
			collected = append(collected, blockLine{blank: true})
			idx++
			continue
		}
		ind := countLeadingSpaces(ln)
		if ind == 0 {
			break
		}
		if blockIndent == 0 {
			blockIndent = ind
		}
		if ind < blockIndent {
			break
		}
		collected = append(collected, blockLine{
			blank:   false,
			indent:  ind - blockIndent,
			content: ln[blockIndent:],
		})
		idx++
	}

	// Trim trailing blank lines for strip/clip semantics (chomp '+' retains them).
	lastNonBlank := len(collected) - 1
	for lastNonBlank >= 0 && collected[lastNonBlank].blank {
		lastNonBlank--
	}
	if lastNonBlank < 0 {
		return "", idx
	}
	trailingBlanks := len(collected) - 1 - lastNonBlank
	contentLines := collected[:lastNonBlank+1]

	var out strings.Builder
	if style == '|' {
		for i, cl := range contentLines {
			if i > 0 {
				out.WriteByte('\n')
			}
			if !cl.blank {
				out.WriteString(cl.content)
			}
		}
	} else {
		// Folded '>' scalar: fold single newlines between normal lines into spaces;
		// preserve blank lines as paragraph breaks and preserve newlines around more-indented lines.
		blankRun := 0
		prevMoreIndented := false
		hasPrev := false
		for _, cl := range contentLines {
			if cl.blank {
				blankRun++
				continue
			}
			moreIndented := cl.indent > 0
			if hasPrev {
				switch {
				case blankRun > 0:
					if prevMoreIndented || moreIndented {
						for range blankRun + 1 {
							out.WriteByte('\n')
						}
					} else {
						for range blankRun {
							out.WriteByte('\n')
						}
					}
				case prevMoreIndented || moreIndented:
					out.WriteByte('\n')
				default:
					out.WriteByte(' ')
				}
			}
			out.WriteString(cl.content)
			blankRun = 0
			prevMoreIndented = moreIndented
			hasPrev = true
		}
	}
	if chomp == '+' {
		for range trailingBlanks + 1 {
			out.WriteByte('\n')
		}
	}
	return out.String(), idx
}

func countLeadingSpaces(s string) int {
	n := 0
	for n < len(s) && s[n] == ' ' {
		n++
	}
	return n
}

func stripYAMLInlineComment(s string) string {
	s = strings.TrimSpace(s)
	for i := 0; i < len(s); i++ {
		if s[i] == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			return strings.TrimSpace(s[:i])
		}
	}
	return s
}

func parseYAMLDoubleQuoted(lines []string, startIdx int, rest string) (string, int) {
	var raw strings.Builder
	raw.WriteString(rest[1:])
	idx := startIdx + 1

	for {
		s := raw.String()
		if val, closed := unquoteYAMLDouble(s); closed {
			return val, idx
		}
		if idx >= len(lines) {
			val, _ := unquoteYAMLDouble(s)
			return val, idx
		}
		raw.WriteByte('\n')
		raw.WriteString(strings.TrimSpace(lines[idx]))
		idx++
	}
}

func unquoteYAMLDouble(s string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '"' {
			return b.String(), true
		}
		if c == '\n' {
			// Fold unescaped multiline break inside double-quoted scalar into a space.
			b.WriteByte(' ')
			continue
		}
		if c == '\\' && i+1 < len(s) {
			i++
			switch s[i] {
			case '"':
				b.WriteByte('"')
			case '\\':
				b.WriteByte('\\')
			case '/':
				b.WriteByte('/')
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case 'b':
				b.WriteByte('\b')
			case 'f':
				b.WriteByte('\f')
			case 'u':
				if i+4 < len(s) {
					if code, err := strconv.ParseUint(s[i+1:i+5], 16, 32); err == nil {
						b.WriteRune(rune(code))
						i += 4
						continue
					}
				}
				b.WriteString(`\u`)
			case '\n':
				// Escaped line break suppresses the newline.
			default:
				b.WriteByte(s[i])
			}
			continue
		}
		b.WriteByte(c)
	}
	return b.String(), false
}

func parseYAMLSingleQuoted(lines []string, startIdx int, rest string) (string, int) {
	var raw strings.Builder
	raw.WriteString(rest[1:])
	idx := startIdx + 1

	for {
		s := raw.String()
		if val, closed := unquoteYAMLSingle(s); closed {
			return val, idx
		}
		if idx >= len(lines) {
			val, _ := unquoteYAMLSingle(s)
			return val, idx
		}
		raw.WriteByte('\n')
		raw.WriteString(strings.TrimSpace(lines[idx]))
		idx++
	}
}

func unquoteYAMLSingle(s string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\'' {
			if i+1 < len(s) && s[i+1] == '\'' {
				b.WriteByte('\'')
				i++
				continue
			}
			return b.String(), true
		}
		if c == '\n' {
			b.WriteByte(' ')
			continue
		}
		b.WriteByte(c)
	}
	return b.String(), false
}
