// Package markdown is the single-source-of-truth pure Markdown processor for
// vela. It performs zero disk I/O and provides unified line splitting, CommonMark
// fenced code block handling, tolerant YAML frontmatter extraction,
// section-merging body chunking, optional summary pseudo-chunk construction,
// and internal link / local attachment extraction.
//
// Both indexing (kb.Sync) and live reading (kb.Get) must share SplitLines and
// ExtractReferences from this package so line numbers, snippets, and references
// are always consistent.
package markdown

// Section-merging body chunker rune budgets.
const (
	// TargetChunkRunes is the preferred rune length for merged body chunks.
	TargetChunkRunes = 800

	// MinChunkRunes is the soft lower bound below which adjacent sibling
	// sections are merged when possible.
	MinChunkRunes = 180

	// MaxChunkRunes is the upper bound above which oversized sections are split
	// on paragraph or line boundaries.
	MaxChunkRunes = 1200

	// MaxContextLineRunes is the maximum rune length of Link.ContextLine and
	// Attachment.ContextLine after rune-safe truncation.
	MaxContextLineRunes = 200
)

// ParsedDoc is the pure output of parsing a single Markdown document.
type ParsedDoc struct {
	// Title is the resolved document title: frontmatter "title" if non-empty,
	// else the first ATX H1 heading outside fenced code blocks, else the base
	// filename without extension.
	Title string

	// Summary is the trimmed frontmatter "summary" (or "description") text, or
	// empty if none is present.
	Summary string

	// Tags is the normalized list of frontmatter tags (nil/empty if absent).
	Tags []string

	// CreatedAt is the raw frontmatter "created" / "created_at" timestamp string
	// if present (numbers preserved via UseNumber, never float64-corrupted).
	CreatedAt string

	// UpdatedAt is the raw frontmatter "updated" / "updated_at" timestamp string
	// if present.
	UpdatedAt string

	// LineCount is the total number of lines produced by SplitLines.
	LineCount int

	// SummaryChunk is non-nil only when Summary is non-empty. It is kept
	// structurally separate from BodyChunks so summary pseudo-chunks can never
	// leak line ranges into body chunk anchors.
	SummaryChunk *SummaryChunk

	// BodyChunks holds the ordered content chunks derived from the document
	// body. Empty for files with no body text.
	BodyChunks []BodyChunk

	// Links holds internal Markdown document links extracted outside fenced
	// code blocks.
	Links []Link

	// Attachments holds local non-Markdown file references (images, PDFs, etc.)
	// extracted outside fenced code blocks.
	Attachments []Attachment
}

// SummaryChunk represents the optional document-level summary pseudo-chunk
// indexed alongside body chunks for retrieval. It carries no line range.
type SummaryChunk struct {
	// Text is the normalized summary text embedded and indexed.
	Text string

	// ContentHash is the deterministic SHA-256 hex digest of Text, used for
	// incremental vector reuse across syncs.
	ContentHash string
}

// BodyChunk represents one contiguous body chunk produced by the
// section-merging chunker.
type BodyChunk struct {
	// Ordinal is the 0-based sequential index of this body chunk within the
	// document.
	Ordinal int

	// HeadingPath is the hierarchical heading breadcrumb (e.g. "Setup > Config")
	// active at the start of the chunk, or empty if before any heading.
	HeadingPath string

	// StartLine is the 1-based inclusive starting line number in SplitLines.
	StartLine int

	// EndLine is the 1-based inclusive ending line number in SplitLines.
	EndLine int

	// Text is the chunk text prepared for BM25 and vector embedding.
	Text string

	// ContentHash is the deterministic SHA-256 hex digest of the chunk's
	// embedding input, used for incremental vector reuse across syncs.
	ContentHash string
}

// Link represents an internal Markdown link to another document within the KB.
type Link struct {
	// TargetPath is the normalized KB-relative slash-separated target path
	// resolved relative to the source document's directory (after Markdown
	// backslash unescape -> url.PathUnescape -> '\' to '/').
	TargetPath string `json:"target_path"`

	// Fragment is the optional "#anchor" fragment without leading "#", if any.
	Fragment string `json:"fragment,omitempty"`

	// RawTarget is the original link destination as written in the Markdown.
	RawTarget string `json:"raw_target"`

	// Text is the link display text.
	Text string `json:"text"`

	// Line is the 1-based line number in SplitLines where the link appears.
	Line int `json:"line"`

	// ContextLine is the trimmed, rune-safe truncated source line containing
	// the link (never splitting multi-byte UTF-8 runes).
	ContextLine string `json:"context_line"`
}

// Attachment represents a local non-Markdown file referenced by a document
// (such as an image, PDF, diagram, or spreadsheet). External URLs (http, https,
// mailto, etc.) are excluded.
type Attachment struct {
	// TargetPath is the normalized KB-relative slash-separated path resolved
	// relative to the source document's directory (after Markdown backslash
	// unescape -> url.PathUnescape -> '\' to '/'). May remain unresolved/raw if
	// it attempts to escape the KB root; callers validating disk existence must
	// enforce root boundaries.
	TargetPath string `json:"target_path"`

	// RawTarget is the original target string as written in the Markdown.
	RawTarget string `json:"raw_target"`

	// Text is the alt text (for images) or link text.
	Text string `json:"text"`

	// Line is the 1-based line number in SplitLines where the reference appears.
	Line int `json:"line"`

	// ContextLine is the trimmed, rune-safe truncated source line containing
	// the reference.
	ContextLine string `json:"context_line"`

	// IsImage reports whether the reference used image syntax ("![alt](target)").
	IsImage bool `json:"is_image"`
}

// SplitLines splits raw document bytes into lines using vela's canonical line
// convention shared by Parse and kb.Get.
//
// Behavior:
//   - Strips a single leading UTF-8 BOM (0xEF 0xBB 0xBF) if present.
//   - Normalizes CRLF ("\r\n") and lone CR ("\r") to LF ("\n").
//   - A single trailing newline at EOF does not produce an extra empty trailing
//     line.
//   - Empty input returns an empty slice (length 0).
//   - Pure function; safe for concurrent calls.
func SplitLines(data []byte) []string {
	panic("not implemented: SplitLines")
}

// Parse parses a Markdown document at KB-relative path docPath from raw bytes.
//
// Behavior:
//   - Uses SplitLines for line numbering.
//   - Parses optional YAML frontmatter starting on line 1 ("---") tolerantly
//     using UseNumber()-equivalent numeric preservation; malformed frontmatter
//     is ignored gracefully rather than failing the parse.
//   - Tracks CommonMark fenced code blocks (backticks and tildes, 3+ chars, up
//     to 3 leading spaces) so headings and links inside code fences are ignored.
//   - Chunks body content using the section-merging algorithm (~800 target,
//     180 min, 1200 max runes) and emits SummaryChunk separately when a
//     non-empty summary is present.
//   - Extracts internal Links and local Attachments using the same rules as
//     ExtractReferences.
//   - Pure function; never fails on malformed Markdown; safe for concurrent
//     calls.
func Parse(docPath string, data []byte) ParsedDoc {
	panic("not implemented: Parse")
}

// ExtractReferences extracts internal Markdown Links and local Attachments from
// raw Markdown bytes for the document at KB-relative path docPath, without
// running full chunking.
//
// Behavior:
//   - Uses SplitLines and CommonMark fenced code block tracking so line numbers
//     and ignored code blocks match Parse exactly.
//   - Applies target normalization in order: Markdown backslash unescape ->
//     url.PathUnescape -> '\' to '/', then resolves relative to docPath's
//     directory.
//   - Excludes external URI schemes (http, https, mailto, tel, data, etc.) and
//     pure fragment links ("#section").
//   - Produces rune-safe truncated ContextLine values.
//   - Pure function; safe for concurrent calls.
func ExtractReferences(docPath string, data []byte) ([]Link, []Attachment) {
	panic("not implemented: ExtractReferences")
}
