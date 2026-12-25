# Third-party notices

tokensave is licensed under the Apache License 2.0 (see `LICENSE`). It includes or was informed by the following third-party works.

## rtk — Apache License 2.0

- Upstream: https://github.com/rtk-ai/rtk
- Copyright 2026 RTK AI Labs
- License: Apache License 2.0 — full text and copyright notice in `THIRD_PARTY_LICENSES_rtk.txt`.
- Included: the 62 TOML files under `internal/filter/rules/` are copied from rtk's `src/filters/` (the upstream `README.md` is omitted). The Go port of the filter engine, the built-in Go filters in `internal/filter/` and the shell command rewriter in `internal/shell/` are new Go implementations based on rtk's behavior; they were rewritten in Go and adapted for tokensave.

Changes made to the copied rtk rules: none (files are bundled unmodified via `go:embed`).

## codegraph — MIT License

- Upstream: https://github.com/colbymchenry/codegraph
- Copyright (c) 2026 Colby Mchenry
- Usage: design reference for code exploration, symbol graph queries and the `ts_*` MCP naming/budgets; the Go implementation in `internal/graph/` and `internal/mcp/` is original and contains no copied source from codegraph.

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.

## billion-context — MIT License

- Upstream: https://github.com/ranxianglei/billion-context
- Copyright (c) 2026 ranxianglei
- Usage: design reference for the conversation compression kernel (ACP: refs, blocks, protected window, compression/decompression, nudges); the Go implementation in `internal/acp/` is original and contains no copied source from billion-context.

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.

## context-mode — Elastic License 2.0 (reference only)

- Upstream: https://github.com/mksglu/context-mode
- Copyright 2026 Mert Koseoglu
- License: Elastic License 2.0 (https://www.elastic.co/licensing/elastic-license) — source-available, not an OSI-approved open-source license. Do not copy its source code into this repository without complying with that license.
- Usage: feature/behavior reference for indexing large tool output and intent-based retrieval. No context-mode source code or assets are included in this repository; the implementation in `internal/index/`, `internal/hooks/` and the `ts_*` indexing tools is an independent Go reimplementation of the described capabilities.

## Go module dependencies

Direct dependencies (see `go.mod` / `go.sum`; build downloads them through the Go module proxy):

- `modernc.org/sqlite` v1.64.0 — BSD-3-Clause (with its transitive `modernc.org/*`, `golang.org/x/sys` etc. dependencies under their respective licenses)
- `github.com/BurntSushi/toml` v1.6.0 — MIT

When redistributing compiled binaries, include the license texts of the bundled Go modules; `go list -m -json all` and each module's cached `LICENSE` file provide the exact texts.
