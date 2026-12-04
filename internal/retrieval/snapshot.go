package retrieval

import (
	"sort"
	"strings"
)

const maxContextLinesPerPeer = 2

type posting struct {
	chunkIdx int
	tf       int
}

type snapshotImpl struct {
	meta                Meta
	docsByPath          map[string]Document
	sortedDocs          []Document
	chunks              []Chunk
	firstBodyChunkByDoc map[string]int
	inlinks             map[string][]LinkRef
	outlinks            map[string][]LinkRef
	validLinkCount      int
	postings            map[string][]posting
	docLens             []int
	avgDL               float64
}

func buildSnapshot(data SnapshotData) *Snapshot {
	impl := &snapshotImpl{
		meta:                data.Meta,
		docsByPath:          make(map[string]Document, len(data.Documents)),
		firstBodyChunkByDoc: make(map[string]int, len(data.Documents)),
		inlinks:             make(map[string][]LinkRef),
		outlinks:            make(map[string][]LinkRef),
		postings:            make(map[string][]posting),
	}

	for _, doc := range data.Documents {
		impl.docsByPath[doc.Path] = doc
	}

	impl.sortedDocs = make([]Document, 0, len(impl.docsByPath))
	for _, doc := range impl.docsByPath {
		impl.sortedDocs = append(impl.sortedDocs, doc)
	}
	sort.Slice(impl.sortedDocs, func(i, j int) bool {
		return impl.sortedDocs[i].Path < impl.sortedDocs[j].Path
	})

	// Copy chunk slice headers while transferring ownership of Vector backing arrays.
	impl.chunks = make([]Chunk, len(data.Chunks))
	copy(impl.chunks, data.Chunks)

	impl.docLens = make([]int, len(impl.chunks))
	var totalTokens int64

	for i, ch := range impl.chunks {
		if !ch.IsSummary {
			if prevIdx, exists := impl.firstBodyChunkByDoc[ch.DocPath]; !exists {
				impl.firstBodyChunkByDoc[ch.DocPath] = i
			} else {
				prev := impl.chunks[prevIdx]
				if ch.Ordinal < prev.Ordinal || (ch.Ordinal == prev.Ordinal && ch.ID < prev.ID) {
					impl.firstBodyChunkByDoc[ch.DocPath] = i
				}
			}
		}

		tokens := tokenize(chunkIndexText(ch))
		impl.docLens[i] = len(tokens)
		totalTokens += int64(len(tokens))

		if len(tokens) == 0 {
			continue
		}
		tfByTerm := make(map[string]int, len(tokens))
		for _, tok := range tokens {
			tfByTerm[tok]++
		}
		for term, tf := range tfByTerm {
			impl.postings[term] = append(impl.postings[term], posting{chunkIdx: i, tf: tf})
		}
	}

	if len(impl.chunks) > 0 {
		impl.avgDL = float64(totalTokens) / float64(len(impl.chunks))
	}

	// Build forward outlink and reverse inlink graphs, filtering dangling targets.
	outAccum := make(map[string]map[string]*linkAccum)
	inAccum := make(map[string]map[string]*linkAccum)

	for _, link := range data.Links {
		if _, ok := impl.docsByPath[link.ToPath]; !ok {
			continue
		}
		impl.validLinkCount++
		addLinkAccum(outAccum, link.FromPath, link.ToPath, link.ContextLine)
		addLinkAccum(inAccum, link.ToPath, link.FromPath, link.ContextLine)
	}

	impl.outlinks = finalizeLinkMap(outAccum)
	impl.inlinks = finalizeLinkMap(inAccum)

	return &Snapshot{impl: impl}
}

type linkAccum struct {
	seen  map[string]struct{}
	lines []string
}

func addLinkAccum(root map[string]map[string]*linkAccum, owner, peer, contextLine string) {
	peers, ok := root[owner]
	if !ok {
		peers = make(map[string]*linkAccum)
		root[owner] = peers
	}
	acc, ok := peers[peer]
	if !ok {
		acc = &linkAccum{
			seen:  make(map[string]struct{}, maxContextLinesPerPeer),
			lines: make([]string, 0, maxContextLinesPerPeer),
		}
		peers[peer] = acc
	}
	if contextLine == "" || len(acc.lines) >= maxContextLinesPerPeer {
		return
	}
	if _, dup := acc.seen[contextLine]; dup {
		return
	}
	acc.seen[contextLine] = struct{}{}
	acc.lines = append(acc.lines, contextLine)
}

func finalizeLinkMap(root map[string]map[string]*linkAccum) map[string][]LinkRef {
	out := make(map[string][]LinkRef, len(root))
	for owner, peers := range root {
		refs := make([]LinkRef, 0, len(peers))
		for peer, acc := range peers {
			refs = append(refs, LinkRef{
				Path:         peer,
				ContextLines: acc.lines,
			})
		}
		sort.Slice(refs, func(i, j int) bool {
			return refs[i].Path < refs[j].Path
		})
		out[owner] = refs
	}
	return out
}

func chunkIndexText(ch Chunk) string {
	if ch.IndexText != "" {
		return ch.IndexText
	}
	return ch.Text
}

func (s *Snapshot) metaValue() Meta {
	if s == nil || s.impl == nil {
		return Meta{}
	}
	return s.impl.meta
}

func (s *Snapshot) countsValue() (docs, chunks, links int) {
	if s == nil || s.impl == nil {
		return 0, 0, 0
	}
	return len(s.impl.docsByPath), len(s.impl.chunks), s.impl.validLinkCount
}

func (s *Snapshot) documentValue(path string) (Document, bool) {
	if s == nil || s.impl == nil {
		return Document{}, false
	}
	doc, ok := s.impl.docsByPath[path]
	return doc, ok
}

func (s *Snapshot) listDocumentsValue(filterPath string) []Document {
	if s == nil || s.impl == nil || len(s.impl.sortedDocs) == 0 {
		return []Document{}
	}
	if filterPath == "" {
		out := make([]Document, len(s.impl.sortedDocs))
		copy(out, s.impl.sortedDocs)
		return out
	}

	out := make([]Document, 0)
	if strings.HasSuffix(filterPath, "/") {
		for _, doc := range s.impl.sortedDocs {
			if strings.HasPrefix(doc.Path, filterPath) {
				out = append(out, doc)
			}
		}
		return out
	}

	dirPrefix := filterPath + "/"
	for _, doc := range s.impl.sortedDocs {
		if doc.Path == filterPath || strings.HasPrefix(doc.Path, dirPrefix) {
			out = append(out, doc)
		}
	}
	return out
}

func (s *Snapshot) linksForValue(docPath string) (inlinks, outlinks []LinkRef) {
	if s == nil || s.impl == nil {
		return []LinkRef{}, []LinkRef{}
	}
	return cloneLinkRefs(s.impl.inlinks[docPath]), cloneLinkRefs(s.impl.outlinks[docPath])
}

func cloneLinkRefs(src []LinkRef) []LinkRef {
	if len(src) == 0 {
		return []LinkRef{}
	}
	dst := make([]LinkRef, len(src))
	for i, ref := range src {
		lines := make([]string, len(ref.ContextLines))
		copy(lines, ref.ContextLines)
		dst[i] = LinkRef{
			Path:         ref.Path,
			ContextLines: lines,
		}
	}
	return dst
}
