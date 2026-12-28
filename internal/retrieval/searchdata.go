package retrieval

import (
	"fmt"
	"math"
	"strings"
)

// docMeta stores pointer-free document metadata; string fields slice SearchData.metaArena.
type docMeta struct {
	pathOff      uint64
	pathLen      uint32
	titleOff     uint64
	titleLen     uint32
	firstBodyIdx int32 // index into SearchData.bodyMeta (equals body chunkID), or -1 if zero body chunks
	summaryChunk int32 // chunkID in [numBody, numChunks), or -1 if no summary pseudo-chunk
	bodyCount    uint32
}

// bodyChunkMeta stores pointer-free metadata strictly for body chunks (never summaries).
type bodyChunkMeta struct {
	ordinal    uint32
	startLine  uint32
	endLine    uint32
	headingOff uint64
	headingLen uint32
}

// textSpan locates one chunk's text bytes within SearchData.textArena.
type textSpan struct {
	off uint64
	len uint32
}

type rawPosting struct {
	termID  uint32
	chunkID uint32
	tf      uint32
}

func buildSearchData(input BuildInput) (*SearchData, error) {
	// Input validation.
	if input.VectorDim < 0 {
		return nil, fmt.Errorf("%w: negative vector dimension %d", ErrInvalidInput, input.VectorDim)
	}
	if len(input.Docs) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: too many documents: %d", ErrInvalidInput, len(input.Docs))
	}
	if len(input.Chunks) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: too many chunks: %d", ErrInvalidInput, len(input.Chunks))
	}
	if input.VectorDim > 0 && len(input.Chunks) > 0 && len(input.Chunks) > math.MaxInt/input.VectorDim {
		return nil, fmt.Errorf("%w: vector matrix size overflow (%d * %d)", ErrInvalidInput, len(input.Chunks), input.VectorDim)
	}

	docIndex := make(map[int64]uint32, len(input.Docs))
	var metaBuf strings.Builder
	docs := make([]docMeta, len(input.Docs))
	firstBodyOrd := make([]int, len(input.Docs))

	for i, doc := range input.Docs {
		if _, dup := docIndex[doc.DocID]; dup {
			return nil, fmt.Errorf("%w: duplicate DocID %d", ErrInvalidInput, doc.DocID)
		}
		if len(doc.Path) > math.MaxUint32 || len(doc.Title) > math.MaxUint32 {
			return nil, fmt.Errorf("%w: document metadata too large for DocID %d", ErrInvalidInput, doc.DocID)
		}
		docIndex[doc.DocID] = uint32(i)

		pathOff := uint64(metaBuf.Len())
		metaBuf.WriteString(doc.Path)
		titleOff := uint64(metaBuf.Len())
		metaBuf.WriteString(doc.Title)

		docs[i] = docMeta{
			pathOff:      pathOff,
			pathLen:      uint32(len(doc.Path)),
			titleOff:     titleOff,
			titleLen:     uint32(len(doc.Title)),
			firstBodyIdx: -1,
			summaryChunk: -1,
		}
		firstBodyOrd[i] = -1
	}

	type ordinalKey struct {
		docIdx  uint32
		ordinal int
	}
	seenOrdinals := make(map[ordinalKey]struct{}, len(input.Chunks))
	hasSummary := make([]bool, len(input.Docs))

	var (
		bodyInputIndices    []int
		summaryInputIndices []int
		totalTextBytes      uint64
	)

	// Validate all chunks and partition body vs summary indices.
	for i, ch := range input.Chunks {
		docIdx, ok := docIndex[ch.DocID]
		if !ok {
			return nil, fmt.Errorf("%w: chunk %d references unknown DocID %d", ErrInvalidInput, i, ch.DocID)
		}
		if len(ch.Text) > math.MaxUint32 || len(ch.HeadingPath) > math.MaxUint32 {
			return nil, fmt.Errorf("%w: chunk %d text or heading too large", ErrInvalidInput, i)
		}
		if input.VectorDim > 0 {
			if len(ch.Vector) != input.VectorDim {
				return nil, fmt.Errorf("%w: chunk %d vector length %d != %d", ErrInvalidInput, i, len(ch.Vector), input.VectorDim)
			}
			for j, v := range ch.Vector {
				if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
					return nil, fmt.Errorf("%w: chunk %d vector[%d] is non-finite", ErrInvalidInput, i, j)
				}
			}
		} else if len(ch.Vector) != 0 {
			return nil, fmt.Errorf("%w: chunk %d has non-empty vector when VectorDim == 0", ErrInvalidInput, i)
		}

		if ch.IsSummary {
			if ch.StartLine != 0 || ch.EndLine != 0 {
				return nil, fmt.Errorf("%w: summary chunk %d must have line range (0, 0), got (%d, %d)", ErrInvalidInput, i, ch.StartLine, ch.EndLine)
			}
			if hasSummary[docIdx] {
				return nil, fmt.Errorf("%w: duplicate summary chunk for DocID %d", ErrInvalidInput, ch.DocID)
			}
			hasSummary[docIdx] = true
			summaryInputIndices = append(summaryInputIndices, i)
		} else {
			if ch.StartLine < 1 || ch.EndLine < ch.StartLine {
				return nil, fmt.Errorf("%w: body chunk %d has invalid line range (%d, %d)", ErrInvalidInput, i, ch.StartLine, ch.EndLine)
			}
			if ch.Ordinal < 0 {
				return nil, fmt.Errorf("%w: body chunk %d has negative ordinal %d", ErrInvalidInput, i, ch.Ordinal)
			}
			if ch.Ordinal > math.MaxUint32 || ch.StartLine > math.MaxUint32 || ch.EndLine > math.MaxUint32 {
				return nil, fmt.Errorf("%w: body chunk %d metadata overflows uint32", ErrInvalidInput, i)
			}
			okKey := ordinalKey{docIdx: docIdx, ordinal: ch.Ordinal}
			if _, dup := seenOrdinals[okKey]; dup {
				return nil, fmt.Errorf("%w: duplicate body chunk ordinal %d for DocID %d", ErrInvalidInput, ch.Ordinal, ch.DocID)
			}
			seenOrdinals[okKey] = struct{}{}
			bodyInputIndices = append(bodyInputIndices, i)
		}
		totalTextBytes += uint64(len(ch.Text))
	}

	numBody := len(bodyInputIndices)
	numChunks := numBody + len(summaryInputIndices)

	bodyMeta := make([]bodyChunkMeta, numBody)
	chunkDoc := make([]uint32, numChunks)
	textSpans := make([]textSpan, numChunks)
	textArena := make([]byte, 0, totalTextBytes)
	chunkLen := make([]uint32, numChunks)

	var vectors []float32
	if input.VectorDim > 0 && numChunks > 0 {
		vectors = make([]float32, numChunks*input.VectorDim)
	}

	// Copy chunk texts, vectors, and metadata into contiguous independent arrays.
	// Body chunks are placed at [0, numBody), summary chunks at [numBody, numChunks).
	for cid, inIdx := range bodyInputIndices {
		ch := input.Chunks[inIdx]
		docIdx := docIndex[ch.DocID]
		chunkDoc[cid] = docIdx

		headOff := uint64(metaBuf.Len())
		metaBuf.WriteString(ch.HeadingPath)
		bodyMeta[cid] = bodyChunkMeta{
			ordinal:    uint32(ch.Ordinal),
			startLine:  uint32(ch.StartLine),
			endLine:    uint32(ch.EndLine),
			headingOff: headOff,
			headingLen: uint32(len(ch.HeadingPath)),
		}

		docs[docIdx].bodyCount++
		if firstBodyOrd[docIdx] < 0 || ch.Ordinal < firstBodyOrd[docIdx] {
			firstBodyOrd[docIdx] = ch.Ordinal
			docs[docIdx].firstBodyIdx = int32(cid)
		}

		textSpans[cid] = textSpan{off: uint64(len(textArena)), len: uint32(len(ch.Text))}
		textArena = append(textArena, ch.Text...)

		if input.VectorDim > 0 {
			copy(vectors[cid*input.VectorDim:(cid+1)*input.VectorDim], ch.Vector)
		}
	}

	for sIdx, inIdx := range summaryInputIndices {
		cid := numBody + sIdx
		ch := input.Chunks[inIdx]
		docIdx := docIndex[ch.DocID]
		chunkDoc[cid] = docIdx
		docs[docIdx].summaryChunk = int32(cid)

		textSpans[cid] = textSpan{off: uint64(len(textArena)), len: uint32(len(ch.Text))}
		textArena = append(textArena, ch.Text...)

		if input.VectorDim > 0 {
			copy(vectors[cid*input.VectorDim:(cid+1)*input.VectorDim], ch.Vector)
		}
	}

	// Build flat CSR BM25 inverted index from copied textArena.
	var (
		termBuf    []byte
		vocabBytes = make(map[string]uint32)
		df         []uint32
		raw        []rawPosting
		tfMap      = make(map[uint32]uint32)
		scratch    []byte
		totalToks  uint64
	)
	type termSlice struct {
		off uint64
		len uint32
	}
	var termSlices []termSlice

	for cid := 0; cid < numChunks; cid++ {
		clear(tfMap)
		sp := textSpans[cid]
		var dl uint32
		scratch = tokenize(string(textArena[sp.off:sp.off+uint64(sp.len)]), scratch, func(tok []byte) {
			dl++
			tid, ok := vocabBytes[string(tok)]
			if !ok {
				tid = uint32(len(df))
				off := uint64(len(termBuf))
				termBuf = append(termBuf, tok...)
				termSlices = append(termSlices, termSlice{off: off, len: uint32(len(tok))})
				// Copy tok to an immutable string key so termBuf growth cannot alias keys.
				vocabBytes[string(tok)] = tid
				df = append(df, 0)
			}
			tfMap[tid]++
		})
		chunkLen[cid] = dl
		totalToks += uint64(dl)
		for tid, tf := range tfMap {
			df[tid]++
			raw = append(raw, rawPosting{
				termID:  tid,
				chunkID: uint32(cid),
				tf:      tf,
			})
		}
	}

	termArena := string(termBuf)
	vocab := make(map[string]uint32, len(termSlices))
	termSpans := make([]termSpan, len(termSlices))
	cursor := make([]uint32, len(termSlices))
	var offset uint32
	for tid, ts := range termSlices {
		term := termArena[ts.off : ts.off+uint64(ts.len)]
		vocab[term] = uint32(tid)
		termSpans[tid] = termSpan{start: offset, count: df[tid]}
		cursor[tid] = offset
		offset += df[tid]
	}

	postings := make([]posting, len(raw))
	for _, rp := range raw {
		pos := cursor[rp.termID]
		postings[pos] = posting{chunkID: rp.chunkID, tf: rp.tf}
		cursor[rp.termID] = pos + 1
	}

	var avgDL float64
	if numChunks > 0 {
		avgDL = float64(totalToks) / float64(numChunks)
	}

	return &SearchData{
		vectorDim: input.VectorDim,
		numBody:   numBody,
		numChunks: numChunks,
		docs:      docs,
		bodyMeta:  bodyMeta,
		chunkDoc:  chunkDoc,
		metaArena: metaBuf.String(),
		textArena: textArena,
		textSpans: textSpans,
		vectors:   vectors,
		termArena: termArena,
		vocab:     vocab,
		termSpans: termSpans,
		postings:  postings,
		chunkLen:  chunkLen,
		avgDL:     avgDL,
	}, nil
}

func (d *SearchData) isSummary(chunkID uint32) bool {
	return int(chunkID) >= d.numBody
}

func (d *SearchData) docPath(docIdx uint32) string {
	dm := d.docs[docIdx]
	return d.metaArena[dm.pathOff : dm.pathOff+uint64(dm.pathLen)]
}

func (d *SearchData) docTitle(docIdx uint32) string {
	dm := d.docs[docIdx]
	return d.metaArena[dm.titleOff : dm.titleOff+uint64(dm.titleLen)]
}

func (d *SearchData) chunkHeading(bodyID uint32) string {
	bm := d.bodyMeta[bodyID]
	return d.metaArena[bm.headingOff : bm.headingOff+uint64(bm.headingLen)]
}

func (d *SearchData) chunkText(chunkID uint32) string {
	sp := d.textSpans[chunkID]
	return string(d.textArena[sp.off : sp.off+uint64(sp.len)])
}

func (d *SearchData) bodyLocation(bodyID uint32) Location {
	bm := d.bodyMeta[bodyID]
	return Location{
		HeadingPath: d.chunkHeading(bodyID),
		StartLine:   int(bm.startLine),
		EndLine:     int(bm.endLine),
	}
}
