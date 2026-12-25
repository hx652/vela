# `vela` Architecture & Design Specification (v2 Multi-KB Harbor)

## 1. Goal & Principles

- **North Star**: Use low-latency, zero-token deterministic retrieval to approximate a "SubAgent that reads the entire Markdown knowledge base" — returning high-density, honest document-level clues and leaving final judgment to the main LLM.
- **Document-level selection**: Chunks exist **only** inside indexing and retrieval as sharp probes. All external interfaces deal exclusively with Markdown files and 1-based file line ranges.
- **Single-process multi-KB harbor with isolated instances**: One `vela` container/process hosts multiple knowledge bases behind a single HTTP port and single `/mcp` endpoint. Inside the process, each KB owns an isolated rebuildable SQLite cache (`<index_dir>/<kb>.db`), an immutable in-memory `Snapshot`, and its own single-writer sync scheduler. Knowledge base directories are mounted read-only (`:ro`).
- **Storage-compute separation + Strict Fail-fast**: `vela` is pure CPU Go with zero local ML/CGo dependencies. Pure in-memory BM25 is the built-in baseline; shared external `/v1/embeddings` and `/v1/rerank` endpoints are explicit optional switches. Misconfiguration, unavailable enabled endpoints, or malformed inference responses fail loudly without silent degradation.
- **Purely local startup & hot reload**: `vela` never auto-syncs on startup or `Reload`, keeping both operations fast, deterministic, and independent of inference endpoint liveness. The thin CLI offers `vela reload --sync` as a convenience wrapper.
- **Zero-coupling standalone watcher**: `vela` never watches files or touches Git. The companion Go `watcher` binary lives in the same repository for convenience but has zero Go import coupling to any `vela` package.

## 2. Runtime Topology & Concurrency Model

Inside `vela serve`:

1. **Transport (`internal/transport`)**: Single HTTP server with two doors behind a shared localhost/empty-`Origin` middleware, `ReadHeaderTimeout` (10s), `IdleTimeout` (60s), and per-body `ReadBodyTimeout` (15s, cleared before handler execution so `/sync` never times out; `WriteTimeout` intentionally unset).
   - `POST /mcp`: Stateless, strictly read-only **Streamable HTTP MCP** exposing 6 fixed tools: `list_kbs` (harbor layer) and `get_meta`, `list`, `search`, `get`, `status` (single-KB layer, requiring `kb`).
   - Plain HTTP JSON API:
     - Harbor: `GET /health`, `GET /kbs`, `POST /reload`
     - Per-KB: `GET /kbs/{kb}/meta`, `POST /kbs/{kb}/sync`, `GET /kbs/{kb}/status`, `GET /kbs/{kb}/list`, `POST /kbs/{kb}/search`, `GET /kbs/{kb}/get`
   - Thin HTTP `Client`: Shares exact DTOs with the server; powers `cmd/vela` subcommands (`docker exec vela vela ...`).

2. **Harbor Facade (`internal/harbor`)**: Owns the immutable, atomically swapped KB roster (`map[name] -> {kb, path, summary, scope}`) and a single lifecycle gate mutex shared by `Reload` and `Close`.
   - Upper transport layers talk exclusively to `*Harbor` (never hold `*kb.KB` handles directly).
   - **Manifest ownership**: `Harbor` owns roster-level `Summary` descriptions and `kb.ContentScope` (`Generation`, ordered `MetaFiles`) in immutable roster entries and composes `harbor.KBSummary` / `harbor.StatusResult`; `internal/kb` only returns KB-owned metadata (`kb.Meta`, `kb.StatusResult`). Declared `meta_files` are validated fail-fast via `KB.ValidateMeta` on startup and `Reload`, served live via `GetMeta`, rejected by `Get` (`ErrMetaFile`), and excluded from content indexing on `Sync` (with `ReloadReport.ContentScopeChanged` enabling `vela reload --sync`).
   - **Explicit `Reload` publication (`(*ReloadReport, error)`)**:
     - Re-reads and strictly validates `kbs.yaml` (requiring an explicit `kbs` key; rejecting same-name path changes).
     - Staging failure returns `(nil, err)` and rolls back newly opened KBs (deleting any newly created empty `.db` files while preserving pre-existing `.db` files), leaving live roster membership untouched.
     - Success returns `(non-nil *ReloadReport, nil)`.
     - Removal delists the KB first by publishing the new roster atomically, then synchronously drains and deletes `<kb>.db` via `kb.CloseAndRemove`. If teardown fails after publication, `Reload` reserves that DB path in `pendingRemovals` (blocking colliding reopens until cleaned) and returns `(non-nil *ReloadReport, cleanupErr)`.

3. **Single-KB Engine (`internal/kb`)**: Owns one knowledge base's live runtime:
   - `atomic.Pointer[retrieval.Snapshot]`: All reads (`List`, `Search`, `Get` links, `Status` counts) acquire the immutable snapshot pointer lock-free.
   - **Single-writer coalescing `Sync`**:
     - Per-KB serialization (different KBs sync in parallel).
     - **No piggybacking**: A request arriving while a round is running waits for a subsequent round started after arrival.
     - **Option merging & waiter cancellation**: Any waiter requesting `Full: true` upgrades the pending round; cancelling one waiter returns `ctx.Err()` promptly without aborting the round for other waiters.
     - **Optimistic concurrency & all-or-nothing fingerprint transition**: Disk scanning, hashing, parsing, and batched `/v1/embeddings` run outside SQLite transactions. Before commit, changed files are hash-verified. On a fingerprint transition (`fullReembed`), any mid-flight edit aborts the transition cleanly without writing mixed vectors. Vectorless upserts (when embedding is disabled) clear the persisted fingerprint so re-enabling embeddings later triggers a clean rebuild.
     - **Snapshot publication recovery**: Post-commit `LoadSnapshotData` runs with `context.Background()`. If reload fails, the KB marks snapshot publication dirty so the next `Sync` retries publication even on an empty disk diff.
   - **`Get`**: Reads live Markdown from disk through an `os.Root` confined handle (verifying resolved in-root symlink targets against `.velaignore` and `.md` rules), slices lines with `markdown.SplitLines`, computes SHA-256 against the captured snapshot to set `Stale`, attaches snapshot `Inlinks`/`Outlinks`, and extracts live local `Attachments` with optional host path prefix mapping and `os.Stat` `Exists`.
   - **`List`**: Queries the published snapshot with optional `path` prefix, `sort` (`path`, `updated`, `created` with `mtime` fallback), and `limit`, returning slimmed `ListItem`s (promoted `created`/`updated`/`mtime`, deduplicated custom `frontmatter`, no `size`).

## 3. Static Package Layout (Strict One-Way DAG)

```text
cmd/
├── vela/                  # Single binary entrypoint (serve + thin HTTP CLI)
└── watcher/               # Standalone multi-directory file watcher CLI

internal/
├── arch_test.go           # Enforces the exact DAG across Imports, TestImports & XTestImports
├── transport/             # Single-port HTTP + Streamable HTTP MCP server & thin Client
├── harbor/                # Multi-KB facade, immutable roster, serialized Reload/Close
├── kb/                    # Single-KB engine (atomic Snapshot, single-writer Sync, Get/List/Status)
├── store/                 # Pure Go SQLite (modernc.org/sqlite): meta, documents, chunks, links
├── retrieval/             # Pure in-memory Snapshot, tokenizer, BM25, vector scan, RRF, aggregation
├── infer/                 # Shared external /v1/embeddings & /v1/rerank HTTP client with strict validation
├── markdown/              # Pure stateless SplitLines, tolerant frontmatter, chunking, links & attachments
├── ignore/                # Pure .velaignore compiler & ancestor-aware matcher
├── config/                # Strict YAML loaders for server.yaml & kbs.yaml + host path prefix mapping
└── watcher/               # Standalone Go fsnotify multi-dir watcher (ZERO internal/* imports)

e2e/
└── e2e_test.go            # Black-box binary E2E tests (zero internal/* imports)
```

**Enforced boundary rules** (verified by `internal/arch_test.go`):
- `internal/ignore`, `internal/markdown`, `internal/config`, `internal/infer`, `internal/retrieval`: zero internal imports.
- `internal/store`: imports only `internal/retrieval`.
- `internal/kb`: imports `internal/ignore`, `internal/markdown`, `internal/retrieval`, `internal/store`, `internal/infer`.
- `internal/harbor`: imports `internal/config`, `internal/ignore`, `internal/infer`, `internal/kb` (never `store` or `retrieval` directly).
- `internal/transport`: imports only `internal/harbor`.
- `internal/watcher` and `e2e`: zero imports of any other `internal/*` package.

## 4. Key Indexing, Retrieval & Persistence Invariants

- **Unified line splitting & link decoding**: `markdown.SplitLines` (UTF-8 BOM removal + CRLF/CR normalization) is shared by `Parse` and `Get` so 1-based file line ranges never drift. Link decoding runs in strict order: Markdown backslash unescape → `url.PathUnescape` → `/` normalization.
- **Chunking & `IsSummary` pseudo-chunk**: CommonMark fenced code blocks are atomic boundaries; short paragraphs within a section merge using `MinChunkRunes=180` / `TargetChunkRunes=800` / `MaxChunkRunes=1200`. A synthetic `IsSummary` pseudo-chunk participates in recall scoring but is excluded from the per-doc 3-chunk Rerank cap and never exposed as a representative body snippet or line range.
- **SQLite durability**: `store.Open` constructs DSNs via `url.URL` with `foreign_keys=on`, `busy_timeout=5000`, `journal_mode=wal`, enforces `MaxOpenConns(1)`, verifies active `journal_mode`, checks `sqlite_master` before schema init, validates `meta.root_path` fail-fast (`ErrRootMismatch`), and uses `INSERT ... ON CONFLICT(path) DO UPDATE` (never `INSERT OR REPLACE`).
- **Retrieval defaults** (validated on `eval/golden_v3.json`, 443 docs / 75 questions): BM25 `k1=1.2, b=0.75` with smoothed RSJ IDF; `legTopK = max(120, limit*25)`; RRF `k=60`; Rerank max 3 body chunks/doc, max 36 total candidates; `maxOtherLocations = 3`; calibrated `sigmoid` low-confidence threshold `0.25` (retaining up to 3 closest hits).
- **Standalone Go `watcher`**: Resolves symlinked target roots, aligns `.watchignore` parsing with `.velaignore` (fail-fast on startup parse error), recovers from `fsnotify.ErrEventOverflow` by reconciling watches and marking targets dirty, runs per-target `sh -c` pipelines serially with bounded 64 KiB diagnostic capture, and cleans up process groups (`-pgid`) after each command and on shutdown.
