package kb

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

func formatUnixNanoRFC3339(ns int64) string {
	if ns <= 0 {
		return ""
	}
	return time.Unix(0, ns).UTC().Format(time.RFC3339)
}

func formatFrontmatterDate(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		_, offset := t.Zone()
		if offset == 0 && t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 && t.Nanosecond() == 0 {
			return t.Format("2006-01-02")
		}
		return t.Format(time.RFC3339)
	}
	return s
}

var sortTimestampLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02",
	"2006-01-02 15:04:05",
	"2006-01-02 15:04",
	"2006-01-02T15:04:05",
	"2006-01-02T15:04",
	"2006/01/02",
}

func parseSortTimestamp(s string) (time.Time, bool) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return time.Time{}, false
	}
	for _, layout := range sortTimestampLayouts {
		if t, err := time.Parse(layout, trimmed); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func decodeRawString(raw json.RawMessage) (string, bool) {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// extractListFrontmatter promotes "created" and "updated" (case-insensitive)
// to top-level formatted strings and strips promoted keys ("title", "summary",
// "created", "updated", case-insensitive) from the remaining JSON object.
func extractListFrontmatter(rawJSON string) (created, updated string, remaining json.RawMessage) {
	if rawJSON == "" || rawJSON == "{}" {
		return "", "", nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(rawJSON), &fields); err != nil || len(fields) == 0 {
		return "", "", nil
	}

	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	// Prefer exact lowercase keys if present; otherwise take first sorted case-insensitive match.
	if raw, ok := fields["created"]; ok {
		if s, ok := decodeRawString(raw); ok {
			created = formatFrontmatterDate(s)
		}
	}
	if raw, ok := fields["updated"]; ok {
		if s, ok := decodeRawString(raw); ok {
			updated = formatFrontmatterDate(s)
		}
	}

	for _, k := range keys {
		switch strings.ToLower(k) {
		case "created":
			if created == "" {
				if s, ok := decodeRawString(fields[k]); ok {
					created = formatFrontmatterDate(s)
				}
			}
			delete(fields, k)
		case "updated":
			if updated == "" {
				if s, ok := decodeRawString(fields[k]); ok {
					updated = formatFrontmatterDate(s)
				}
			}
			delete(fields, k)
		case "title", "summary":
			delete(fields, k)
		}
	}

	if len(fields) == 0 {
		return created, updated, nil
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return created, updated, nil
	}
	return created, updated, json.RawMessage(encoded)
}

func (e *engine) list(req ListRequest) (ListResult, error) {
	if !e.beginOp() {
		return ListResult{}, ErrClosed
	}
	defer e.endOp()

	// Input validation.
	normFilter, err := validateFilterPath(req.Path)
	if err != nil {
		return ListResult{}, err
	}
	switch req.Sort {
	case "", "path", "updated", "created":
	default:
		return ListResult{}, fmt.Errorf("%w: invalid sort %q (must be path, updated, or created)", ErrInvalidInput, req.Sort)
	}
	if req.Limit != nil && *req.Limit <= 0 {
		return ListResult{}, fmt.Errorf("%w: limit must be >= 1", ErrInvalidInput)
	}

	snap := e.snap.Load()
	docs := snap.ListDocuments(normFilter)

	type listEntry struct {
		item      ListItem
		primaryTS time.Time
		mtimeNano int64
	}

	entries := make([]listEntry, 0, len(docs))
	for _, doc := range docs {
		created, updated, fm := extractListFrontmatter(doc.FrontmatterJSON)
		item := ListItem{
			Path:        doc.Path,
			Title:       doc.Title,
			Summary:     doc.Summary,
			Created:     created,
			Updated:     updated,
			Mtime:       formatUnixNanoRFC3339(doc.MtimeUnixNano),
			TotalLines:  doc.TotalLines,
			Frontmatter: fm,
		}

		var mtimeTime time.Time
		if doc.MtimeUnixNano > 0 {
			mtimeTime = time.Unix(0, doc.MtimeUnixNano).UTC()
		}

		var primaryTS time.Time
		switch req.Sort {
		case "updated":
			if ts, ok := parseSortTimestamp(updated); ok {
				primaryTS = ts
			} else if ts, ok := parseSortTimestamp(created); ok {
				primaryTS = ts
			} else {
				primaryTS = mtimeTime
			}
		case "created":
			if ts, ok := parseSortTimestamp(created); ok {
				primaryTS = ts
			} else {
				primaryTS = mtimeTime
			}
		}

		entries = append(entries, listEntry{
			item:      item,
			primaryTS: primaryTS,
			mtimeNano: doc.MtimeUnixNano,
		})
	}

	switch req.Sort {
	case "updated", "created":
		sort.Slice(entries, func(i, j int) bool {
			if !entries[i].primaryTS.Equal(entries[j].primaryTS) {
				return entries[i].primaryTS.After(entries[j].primaryTS)
			}
			if entries[i].mtimeNano != entries[j].mtimeNano {
				return entries[i].mtimeNano > entries[j].mtimeNano
			}
			return entries[i].item.Path < entries[j].item.Path
		})
	default:
		sort.Slice(entries, func(i, j int) bool {
			return entries[i].item.Path < entries[j].item.Path
		})
	}

	total := len(entries)
	if req.Limit != nil && *req.Limit < len(entries) {
		entries = entries[:*req.Limit]
	}

	items := make([]ListItem, len(entries))
	for i, entry := range entries {
		items[i] = entry.item
	}

	return ListResult{
		KB:    e.name,
		Total: total,
		Count: len(items),
		Items: items,
	}, nil
}
