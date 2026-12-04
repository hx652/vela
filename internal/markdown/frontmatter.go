package markdown

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

var jsonNumberRe = regexp.MustCompile(`^-?(?:0|[1-9][0-9]*)(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?$`)

type frontmatterResult struct {
	title     string
	summary   string
	jsonText  string
	bodyStart int
}

// parseFrontmatter extracts optional YAML frontmatter from the start of lines.
// Malformed or non-mapping YAML is tolerated by treating the document as having
// no frontmatter (bodyStart == 0, jsonText == "{}").
func parseFrontmatter(lines []string) frontmatterResult {
	empty := frontmatterResult{jsonText: "{}", bodyStart: 0}
	if len(lines) < 2 {
		return empty
	}
	if strings.TrimRight(lines[0], " \t") != "---" {
		return empty
	}

	endIdx := -1
	for i := 1; i < len(lines); i++ {
		trimmed := strings.TrimRight(lines[i], " \t")
		if trimmed == "---" || trimmed == "..." {
			endIdx = i
			break
		}
	}
	if endIdx < 0 {
		return empty
	}

	yamlText := strings.Join(lines[1:endIdx], "\n")
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(yamlText), &doc); err != nil {
		return empty
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return empty
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return empty
	}

	budget := maxYAMLNodes
	val, ok := yamlNodeToJSONValue(root, 0, &budget)
	if !ok {
		return empty
	}
	converted, ok := val.(map[string]any)
	if !ok {
		return empty
	}

	encoded, err := json.Marshal(converted)
	if err != nil {
		return empty
	}

	res := frontmatterResult{
		jsonText:  string(encoded),
		bodyStart: endIdx + 1,
	}
	if v, ok := converted["title"].(string); ok {
		res.title = strings.TrimSpace(v)
	}
	if v, ok := converted["summary"].(string); ok {
		res.summary = strings.TrimSpace(v)
	}
	return res
}

const (
	maxYAMLDepth = 64
	maxYAMLNodes = 10000
)

func yamlNodeToJSONValue(node *yaml.Node, depth int, remaining *int) (any, bool) {
	if depth > maxYAMLDepth || *remaining <= 0 {
		return nil, false
	}
	*remaining--
	if node == nil {
		return nil, true
	}

	switch node.Kind {
	case yaml.AliasNode:
		return yamlNodeToJSONValue(node.Alias, depth+1, remaining)

	case yaml.MappingNode:
		m := make(map[string]any, len(node.Content)/2)
		for i := 0; i+1 < len(node.Content); i += 2 {
			keyNode := node.Content[i]
			valNode := node.Content[i+1]
			val, ok := yamlNodeToJSONValue(valNode, depth+1, remaining)
			if !ok {
				return nil, false
			}
			m[keyNode.Value] = val
		}
		return m, true

	case yaml.SequenceNode:
		arr := make([]any, 0, len(node.Content))
		for _, item := range node.Content {
			val, ok := yamlNodeToJSONValue(item, depth+1, remaining)
			if !ok {
				return nil, false
			}
			arr = append(arr, val)
		}
		return arr, true

	case yaml.ScalarNode:
		return yamlScalarToJSONValue(node), true

	default:
		return nil, true
	}
}

func yamlScalarToJSONValue(node *yaml.Node) any {
	switch node.ShortTag() {
	case "!!null":
		return nil
	case "!!bool":
		var b bool
		if err := node.Decode(&b); err == nil {
			return b
		}
		return node.Value
	case "!!int":
		if jsonNumberRe.MatchString(node.Value) {
			return json.Number(node.Value)
		}
		var i64 int64
		if err := node.Decode(&i64); err == nil {
			return json.Number(strconv.FormatInt(i64, 10))
		}
		var u64 uint64
		if err := node.Decode(&u64); err == nil {
			return json.Number(strconv.FormatUint(u64, 10))
		}
		return node.Value
	case "!!float":
		if jsonNumberRe.MatchString(node.Value) {
			return json.Number(node.Value)
		}
		var f float64
		if err := node.Decode(&f); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return json.Number(strconv.FormatFloat(f, 'g', -1, 64))
		}
		return node.Value
	default:
		return node.Value
	}
}
