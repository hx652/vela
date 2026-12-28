package markdown

import (
	"strings"

	"gopkg.in/yaml.v3"
)

type frontmatter struct {
	title     string
	summary   string
	tags      []string
	createdAt string
	updatedAt string
}

// parseFrontmatter tolerantly extracts optional YAML frontmatter beginning on
// line 1 ("---") and ending at "---" or "...". Invalid YAML or non-mapping
// roots are ignored gracefully, returning bodyStart == 0 so no content is lost.
func parseFrontmatter(lines []string) (frontmatter, int) {
	if len(lines) < 2 {
		return frontmatter{}, 0
	}
	if strings.TrimRight(lines[0], " \t") != "---" {
		return frontmatter{}, 0
	}

	closeIdx := -1
	for i := 1; i < len(lines); i++ {
		delim := strings.TrimRight(lines[i], " \t")
		if delim == "---" || delim == "..." {
			closeIdx = i
			break
		}
	}
	if closeIdx < 0 {
		return frontmatter{}, 0
	}

	rawYAML := strings.Join(lines[1:closeIdx], "\n")
	if strings.TrimSpace(rawYAML) == "" {
		return frontmatter{}, closeIdx + 1
	}

	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(rawYAML), &doc); err != nil {
		return frontmatter{}, 0
	}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		// Comment-only or empty document.
		return frontmatter{}, closeIdx + 1
	}

	root := resolveAlias(doc.Content[0])
	if root == nil || root.Kind != yaml.MappingNode {
		return frontmatter{}, 0
	}

	var fm frontmatter
	var description, createdAlt, updatedAlt string
	for i := 0; i+1 < len(root.Content); i += 2 {
		keyNode := resolveAlias(root.Content[i])
		valNode := resolveAlias(root.Content[i+1])
		if keyNode == nil || keyNode.Kind != yaml.ScalarNode {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(keyNode.Value))
		switch key {
		case "title":
			fm.title = scalarString(valNode)
		case "summary":
			fm.summary = scalarString(valNode)
		case "description":
			description = scalarString(valNode)
		case "tags":
			fm.tags = extractTags(valNode)
		case "created":
			fm.createdAt = scalarString(valNode)
		case "created_at":
			createdAlt = scalarString(valNode)
		case "updated":
			fm.updatedAt = scalarString(valNode)
		case "updated_at":
			updatedAlt = scalarString(valNode)
		}
	}

	if fm.summary == "" {
		fm.summary = description
	}
	if fm.createdAt == "" {
		fm.createdAt = createdAlt
	}
	if fm.updatedAt == "" {
		fm.updatedAt = updatedAlt
	}

	return fm, closeIdx + 1
}

func resolveAlias(n *yaml.Node) *yaml.Node {
	for depth := 0; n != nil && n.Kind == yaml.AliasNode && depth < 16; depth++ {
		n = n.Alias
	}
	return n
}

func scalarString(n *yaml.Node) string {
	if n == nil || n.Kind != yaml.ScalarNode || n.Tag == "!!null" {
		return ""
	}
	return strings.TrimSpace(n.Value)
}

func extractTags(n *yaml.Node) []string {
	if n == nil || n.Tag == "!!null" {
		return nil
	}

	var raw []string
	switch n.Kind {
	case yaml.SequenceNode:
		for _, elem := range n.Content {
			if s := scalarString(resolveAlias(elem)); s != "" {
				raw = append(raw, s)
			}
		}
	case yaml.ScalarNode:
		for _, part := range strings.Split(n.Value, ",") {
			if s := strings.TrimSpace(part); s != "" {
				raw = append(raw, s)
			}
		}
	default:
		return nil
	}

	if len(raw) == 0 {
		return nil
	}

	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, tag := range raw {
		if _, dup := seen[tag]; dup {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
	}
	return out
}
