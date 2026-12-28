package scope

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type ignoreRule struct {
	pattern  string
	anchored bool
	dirOnly  bool
}

type compiledScope struct {
	ignoreRules []ignoreRule
	metaSet     map[string]struct{}
	fingerprint string
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func normalizeRelPath(rel string) (string, error) {
	if rel == "" {
		return "", fmt.Errorf("%w: empty path", ErrPathEscape)
	}
	if strings.ContainsRune(rel, '\x00') {
		return "", fmt.Errorf("%w: path contains NUL byte", ErrPathEscape)
	}

	s := strings.ReplaceAll(rel, "\\", "/")
	if strings.HasPrefix(s, "/") || (len(s) >= 3 && isASCIIAlpha(s[0]) && s[1] == ':' && s[2] == '/') {
		return "", fmt.Errorf("%w: absolute path %q", ErrPathEscape, rel)
	}

	cleaned := path.Clean(s)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("%w: invalid or escaping path %q", ErrPathEscape, rel)
	}
	return cleaned, nil
}

func parseIgnoreRules(content []byte) ([]ignoreRule, error) {
	if len(content) == 0 {
		return nil, nil
	}

	raw := strings.TrimPrefix(string(content), "\xef\xbb\xbf")
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\r", "\n")

	lines := strings.Split(raw, "\n")
	rules := make([]ignoreRule, 0, len(lines))
	for i, line := range lines {
		lineNum := i + 1
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "!") {
			return nil, fmt.Errorf("%w: line %d: negation rule %q is not supported", ErrInvalidIgnoreRule, lineNum, trimmed)
		}
		if strings.Contains(trimmed, "**") {
			return nil, fmt.Errorf("%w: line %d: globstar '**' in %q is not supported", ErrInvalidIgnoreRule, lineNum, trimmed)
		}

		pat := trimmed
		dirOnly := strings.HasSuffix(pat, "/")
		if dirOnly {
			pat = strings.TrimRight(pat, "/")
		}
		// Record root-anchoring before stripping leading slashes.
		anchored := strings.HasPrefix(pat, "/")
		if anchored {
			pat = strings.TrimLeft(pat, "/")
		}
		if strings.Contains(pat, "/") {
			anchored = true
		}
		if pat == "" || pat == "." {
			return nil, fmt.Errorf("%w: line %d: empty rule %q", ErrInvalidIgnoreRule, lineNum, trimmed)
		}
		if strings.Contains(pat, "//") || strings.HasPrefix(pat, "./") {
			pat = path.Clean(pat)
			if pat == "" || pat == "." {
				return nil, fmt.Errorf("%w: line %d: empty rule %q", ErrInvalidIgnoreRule, lineNum, trimmed)
			}
		}
		if _, err := path.Match(pat, ""); err != nil {
			return nil, fmt.Errorf("%w: line %d: invalid glob %q: %v", ErrInvalidIgnoreRule, lineNum, trimmed, err)
		}

		rules = append(rules, ignoreRule{
			pattern:  pat,
			anchored: anchored,
			dirOnly:  dirOnly,
		})
	}
	return rules, nil
}

func (s *compiledScope) match(normRel string, isDir bool) bool {
	if normRel == "" || normRel == "." {
		return false
	}

	parts := strings.Split(normRel, "/")
	end := 0
	for i, seg := range parts {
		if i > 0 {
			end++ // separator '/'
		}
		end += len(seg)

		// Built-in rule: ignore .git and all hidden dot-prefixed entries.
		if strings.HasPrefix(seg, ".") {
			return true
		}
		if len(s.ignoreRules) == 0 {
			continue
		}

		elemIsDir := isDir || i < len(parts)-1
		prefix := normRel[:end]
		for _, rule := range s.ignoreRules {
			if rule.dirOnly && !elemIsDir {
				continue
			}
			target := seg
			if rule.anchored {
				target = prefix
			}
			if matched, _ := path.Match(rule.pattern, target); matched {
				return true
			}
		}
	}
	return false
}

func computeFingerprint(ignoreRules []ignoreRule, metaSet map[string]struct{}) string {
	// Without negation rules, ignore rules are a pure union; sorting unique
	// canonical forms makes the digest invariant to order, duplicates, comments,
	// blank lines, BOM, and line endings.
	ruleKeys := make([]string, 0, len(ignoreRules))
	seenRules := make(map[string]struct{}, len(ignoreRules))
	for _, r := range ignoreRules {
		var b strings.Builder
		if r.anchored {
			b.WriteByte('A')
		} else {
			b.WriteByte('U')
		}
		if r.dirOnly {
			b.WriteByte('D')
		} else {
			b.WriteByte('F')
		}
		b.WriteByte(':')
		b.WriteString(r.pattern)
		key := b.String()
		if _, ok := seenRules[key]; ok {
			continue
		}
		seenRules[key] = struct{}{}
		ruleKeys = append(ruleKeys, key)
	}
	sort.Strings(ruleKeys)

	metaKeys := make([]string, 0, len(metaSet))
	for m := range metaSet {
		metaKeys = append(metaKeys, m)
	}
	sort.Strings(metaKeys)

	h := sha256.New()
	h.Write([]byte("scope-v1\n"))
	writeTaggedList(h, "rules", ruleKeys)
	writeTaggedList(h, "meta", metaKeys)
	return hex.EncodeToString(h.Sum(nil))
}

func writeTaggedList(h interface{ Write([]byte) (int, error) }, label string, items []string) {
	h.Write([]byte(label))
	h.Write([]byte(":"))
	h.Write([]byte(strconv.Itoa(len(items))))
	h.Write([]byte("\n"))
	for _, item := range items {
		h.Write([]byte(strconv.Itoa(len(item))))
		h.Write([]byte(":"))
		h.Write([]byte(item))
		h.Write([]byte("\x00"))
	}
}

func relWithinRoot(canonRoot, absTarget string) (string, error) {
	rel, err := filepath.Rel(canonRoot, absTarget)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrPathEscape, err)
	}
	slashRel := filepath.ToSlash(rel)
	if slashRel == ".." || strings.HasPrefix(slashRel, "../") || strings.HasPrefix(slashRel, "/") {
		return "", fmt.Errorf("%w: resolved path escapes knowledge base root", ErrPathEscape)
	}
	return slashRel, nil
}

func checkMetaOnDisk(canonRoot, norm string, rules *compiledScope) error {
	joined := filepath.Join(canonRoot, filepath.FromSlash(norm))
	resolved, err := filepath.EvalSymlinks(joined)
	if err == nil {
		resolved = filepath.Clean(resolved)
		targetRel, relErr := relWithinRoot(canonRoot, resolved)
		if relErr != nil {
			return fmt.Errorf("meta file %q: %w", norm, relErr)
		}
		if targetRel == "." {
			return fmt.Errorf("%w: meta file %q resolves to knowledge base root", ErrPathEscape, norm)
		}
		isTargetDir := false
		if st, statErr := os.Stat(resolved); statErr == nil {
			isTargetDir = st.IsDir()
		}
		if rules.match(targetRel, isTargetDir) {
			return fmt.Errorf("%w: %q resolves to ignored path %q", ErrMetaIgnoredConflict, norm, targetRel)
		}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("meta file %q: %w", norm, err)
	}

	// Meta file does not currently exist (or is a dangling symlink); check the
	// nearest existing ancestor directory for symlink escapes or ignored dirs.
	for dir := filepath.Dir(joined); dir != canonRoot && dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		resolvedDir, dirErr := filepath.EvalSymlinks(dir)
		if dirErr != nil {
			if errors.Is(dirErr, fs.ErrNotExist) {
				continue
			}
			return fmt.Errorf("meta file %q: %w", norm, dirErr)
		}
		resolvedDir = filepath.Clean(resolvedDir)
		targetRel, relErr := relWithinRoot(canonRoot, resolvedDir)
		if relErr != nil {
			return fmt.Errorf("meta file %q: %w", norm, relErr)
		}
		if targetRel != "." && rules.match(targetRel, true) {
			return fmt.Errorf("%w: %q parent resolves to ignored directory %q", ErrMetaIgnoredConflict, norm, targetRel)
		}
		break
	}
	return nil
}

func mergeClass(a, b FileClass) FileClass {
	if a == ClassIgnored || b == ClassIgnored {
		return ClassIgnored
	}
	if a == ClassMeta || b == ClassMeta {
		return ClassMeta
	}
	return ClassContent
}

func (c *Classifier) classifyNormalized(norm string, isDir bool) FileClass {
	if c.rules.match(norm, isDir) {
		return ClassIgnored
	}
	if !isDir {
		if _, ok := c.rules.metaSet[norm]; ok {
			return ClassMeta
		}
	}
	return ClassContent
}

func newClassifier(rootDir string, metaFiles []string, ignoreFileContent []byte) (*Classifier, error) {
	// Validate and canonicalize root directory.
	if rootDir == "" {
		return nil, fmt.Errorf("scope: root directory is empty: %w", fs.ErrNotExist)
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, err
	}
	canonRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, err
	}
	canonRoot = filepath.Clean(canonRoot)
	info, err := os.Stat(canonRoot)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("scope: root path %q is not a directory", rootDir)
	}

	// Parse ignore rules and validate declared meta_files against them.
	ignoreRules, err := parseIgnoreRules(ignoreFileContent)
	if err != nil {
		return nil, err
	}

	normMeta := make([]string, 0, len(metaFiles))
	metaSet := make(map[string]struct{}, len(metaFiles))
	compiled := &compiledScope{
		ignoreRules: ignoreRules,
		metaSet:     metaSet,
	}

	for _, mf := range metaFiles {
		norm, normErr := normalizeRelPath(mf)
		if normErr != nil {
			return nil, fmt.Errorf("meta file %q: %w", mf, normErr)
		}
		if compiled.match(norm, false) {
			return nil, fmt.Errorf("%w: %q", ErrMetaIgnoredConflict, norm)
		}
		if err := checkMetaOnDisk(canonRoot, norm, compiled); err != nil {
			return nil, err
		}
		normMeta = append(normMeta, norm)
		metaSet[norm] = struct{}{}
	}

	compiled.fingerprint = computeFingerprint(ignoreRules, metaSet)
	return &Classifier{
		rootDir:   canonRoot,
		metaFiles: normMeta,
		rules:     compiled,
	}, nil
}

func loadClassifier(rootDir string, metaFiles []string) (*Classifier, error) {
	if rootDir == "" {
		return nil, fmt.Errorf("scope: root directory is empty: %w", fs.ErrNotExist)
	}
	data, err := os.ReadFile(filepath.Join(rootDir, DefaultIgnoreFile))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		data = nil
	}
	return newClassifier(rootDir, metaFiles, data)
}

func (c *Classifier) resolve(relPath string) (ResolvedPath, error) {
	norm, err := normalizeRelPath(relPath)
	if err != nil {
		return ResolvedPath{}, err
	}

	joined := filepath.Join(c.rootDir, filepath.FromSlash(norm))
	resolved, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return ResolvedPath{}, err
	}
	resolved = filepath.Clean(resolved)

	targetRel, err := relWithinRoot(c.rootDir, resolved)
	if err != nil {
		return ResolvedPath{}, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return ResolvedPath{}, err
	}
	isDir := info.IsDir()

	lexClass := c.classifyNormalized(norm, isDir)
	targetClass := ClassContent
	if targetRel != "." {
		targetClass = c.classifyNormalized(targetRel, isDir)
	}
	return ResolvedPath{
		RelPath:       norm,
		AbsPath:       resolved,
		TargetRelPath: targetRel,
		Class:         mergeClass(lexClass, targetClass),
	}, nil
}
