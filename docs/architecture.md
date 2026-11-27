# `vela` Architecture & Design Specification (v2)

## 1. Goal & Principles

- **North Star**: Use low-latency, zero-token deterministic retrieval to approximate a "SubAgent that reads the entire Markdown knowledge base" — returning high-density, honest document-level clues and leaving final judgment to the main LLM.
- **Document-level selection**: Chunks exist **only** inside indexing & retrieval as sharp probes. All external interfaces deal exclusively with Markdown files and line ranges.
- **Single KB, single instance**: 1 Markdown directory ↔ 1 `vela serve` process ↔ 1 rebuildable SQLite cache file (`vela.db`). Multiple Harnesses / Sessions share the same `vela serve` process.
- **Storage-compute separation + Strict Fail-fast**: `vela` is pure CPU Go with zero local ML/CGo dependencies. BM25 is the built-in baseline; external `/v1/embeddings` and `/v1/rerank` are explicit optional switches. Whenever an enabled external service is misconfigured or unavailable (at startup, `sync`, or `search`), fail immediately and loudly — **never silently or partially degrade**.
- **No built-in watcher, no Git manipulation**: External callers (watcher, git hook, CLI) trigger `sync`.

## 2. Runtime Topology & Concurrency Model

Inside `vela serve`:
1. **HTTP / MCP Server (`internal/server`)**: Thin protocol translator.
   - `POST /mcp`: **Streamable HTTP** (stateless, read-only) exposing 4 MCP tools: `list`, `search`, `get`, `status`.
   - Local HTTP API: `GET /status`, `GET /list`, `POST /search`, `GET /get`, `POST /sync`, `GET /health`.
2. **Core Service (`internal/engine`)**: Owns all 5 operations (`List`, `Search`, `Get`, `Status`, `Sync`).
   - Holds `atomic.Pointer[index.Snapshot]`: all concurrent reads grab the current immutable snapshot pointer lock-free (zero copy, 1 copy in RAM during reads; at most 2 copies briefly during atomic swap).
   - **Single-writer coalescing `Sync`**:
     - Only one sync runs at a time.
     - Slow work (directory scan, hash, Markdown parse/chunk, batched `/v1/embeddings` calls) runs **outside** any SQLite transaction and never blocks reads.
     - Before writing SQLite, re-verify changed files' content hashes (optimistic concurrency).
     - Commit via a short SQLite write transaction, build a brand-new immutable `index.Snapshot`, and atomically swap the pointer.
     - **Coalescing guarantee**: A `sync` request arriving while a sync is already in progress MUST NOT piggyback on the in-flight pass (which may have already scanned disk before the caller's file edits); it MUST wait until a pass that **started after the request arrived** completes.
   - **Startup behavior**: Load existing SQLite data into initial `index.Snapshot` immediately so the server is readable in milliseconds, and kick off an asynchronous incremental `sync` in the background.
   - **`get` staleness check**: Reads the live file from disk, computes SHA-256 of the bytes already read, and compares against the snapshot's `Document.ContentHash`. If modified since last sync (or not yet indexed), sets `ModifiedSinceSync` / `NotIndexed` and a clear `StaleNotice`.
   - **`status` lag calculation**: Performs a lightweight directory walk using `os.Stat` (comparing path set + `mtime` + `size` against snapshot's `Document` metadata, without reading file contents) to report `PendingAdded`, `PendingModified`, `PendingDeleted`. Also runs short-timeout (~500ms) health checks on enabled Embedder / Reranker endpoints.

## 3. Static Package Layout (Strict One-Way DAG)

```text
cmd/vela/                  # Single binary entrypoint (serve + thin HTTP CLI)
internal/
├── server/                # HTTP + Streamable HTTP MCP adapter (depends on engine, model)
├── engine/                # Core orchestration: search.go, sync.go, snapshot.go, engine.go
├── markdown/  ┐           # Pure stateless parser: Markdown -> (Document, []Chunk, []Link)
├── index/     │           # Immutable IndexSnapshot: in-memory BM25 + vector scan + link lookup
├── store/     │           # Pure Go SQLite (modernc.org/sqlite): 4 tables (meta, documents, chunks, links)
├── inference/ ┘           # External /v1/embeddings (batched) & /v1/rerank (logit->sigmoid) clients
└── model/                 # Pure data structs + canonical BuildIndexText / EmbeddingCacheKey
```

**Enforced boundary rules** (verified by `internal/arch_test.go` via `go list -deps`):
- `internal/model` imports NO other `internal/*` packages.
- `internal/markdown`, `internal/index`, `internal/store`, `internal/inference` may ONLY import `internal/model` (zero cross-imports among themselves, never import `engine` or `server`).
- `internal/server` imports ONLY `internal/engine` and `internal/model` (never `store`, `index`, `markdown`, or `inference`).

## 4. Key Retrieval & Indexing Rules

- **Canonical index text**: `model.BuildIndexText(title, headingChain, text)` is the single source of truth used by BM25 tokenization, Embedding input, and Reranker document input.
- **Embedding cache key**: `model.EmbeddingCacheKey(indexText, embedFingerprint)` = `SHA256(embedFingerprint + "\x00" + indexText)`. Changing title, heading, body, or embedder fingerprint automatically invalidates that chunk's cached vector.
- **Summary pseudo-chunk**: When a document has a non-empty `Summary` (or `Title`), emit a dedicated high-density pseudo-chunk (`IsSummary: true`, `StartLine: 1`, `EndLine: frontmatter/header end`) combining `title + summary` so cross-section queries still match the document.
- **Markdown links**: Document-to-document (`FromPath -> ToPath`), carrying trimmed & truncated `ContextLine` (max 150 runes). Returned on `get` as `Inlinks` and `Outlinks`, grouped by peer path (capped to 2 context lines per peer).
- **BM25**: Pure in-memory inverted index with CJK bigram + ASCII word tokenizer (zero query syntax exposed; keywords are plain terms tokenized identically to documents).
- **Fusion & Reranking**:
  - When Embedding is enabled: fuse BM25 and Vector chunk rankings via strictly monotonic RRF (`1 / (60 + rank)`).
  - Cap chunks per document (e.g., max 3 chunks per doc) before selecting top ~25–30 candidate chunks for Reranker so long documents never crowd out shorter notes.
  - When Reranker is enabled: send `(question, [candidate.IndexText...])` in a single `/v1/rerank` call; convert raw logits via sigmoid `1 / (1 + exp(-x))` when scores are logits (configurable/auto-handled cleanly in `inference`) and rank by rerank score.
  - Aggregate back to document-level `SearchHit`s (keeping the highest-scoring non-summary or best representative chunk per doc).
  - **Low confidence**: Never hide weak matches with an empty result when docs exist; return top 2–3 closest hits with `LowConfidence: true` and an explicit `LowConfidenceReason`.
