# The Go Programming Language Illium

Go is an open source programming language that makes it easy to build simple,
reliable, and efficient software.

This fork is a personal Go branch maintained by 404Setup.

## Features

Compatible with upstream Go syntax and standard library APIs, with targeted compiler, runtime, and standard library improvements for throughput and lower memory overhead.

- **Compiler & Toolchain**: Expanded optimization options, improved code generation, and faster incremental builds with compact build caching.
- **Runtime & Reflection**: Lower-overhead memory management, faster GC sweeping, and accelerated reflection checks and calls.
- **Concurrency (`sync/v2`, `sync/atomic/v2`)**: Ergonomic generic synchronization primitives, concurrent containers, and low-overhead atomic values.
- **Encoding & Formatting (`json`, `json/v2`, `xml`, `base64`, `hex`, `fmt`, `io`)**: Higher-throughput serialization, vectorized binary/text codecs, and reduced-allocation formatting and reading.
- **Networking & HTTP (`net`, `net/http`, `net/http/server`)**: Faster DNS and HTTP header/request handling, alongside an ergonomic `net/http/server` package with routing, middleware, and built-in content compression.

---

## Benchmarks

Measured on `linux/amd64` (Intel Xeon @ 2.30GHz, AVX2, `-cpu=2`) against upstream Go `1.27.4`.

### Compiler, Runtime & `reflect`

| Area | Benchmark | Go `1.27.4` | Illium | Delta |
| :--- | :--- | ---: | ---: | :--- |
| Compiler (`-o3`) | `LoopInterchange` (512×512) / `CostBasedInlining` | 247.5 µs / 10.04 ns | **158.3 µs / 5.54 ns** | **1.56× / 1.81×** |
| Compiler (`-o3`/`-fmth`) | `LoopUnrollFull` (8-trip) / `math.Pow` | 6.42 / 96.85 ns | **2.73 / 53.06 ns** | **2.35× / 1.83×** |
| Stack SBO | `make([]byte, 128)` / `[]byte(s)` (48 B) | 100.2 / 45.70 ns | **5.50 / 3.13 ns** | **1 → 0 allocs** |
| Runtime / `reflect` | `GCSpanSetResetEmpty` / `reflect.Comparable` | — / 320.5 ns | **932.9 / 30.31 ns** | **7 → 0 allocs** |
| Build (`2 vCPU`, cold) | `go build std` (`383` vs `478` pkgs) / 30-pkg app | 69.83 s / 16.30 s | **71.27 s / 12.03 s** | **+22% pkg throughput / 1.35×** |
| Build (`2 vCPU`, warm) | `go test fmt encoding/{json,hex}` / 30-pkg app | 415.7 / 166.2 ms | **214.9 / 64.5 ms** | **1.93× / 2.58×** |
| Build Cache (`std`) | `GOCACHE` size / total files (`go build std`) | 182.9 MB / 2,696 | **56.36 MB / 18** | **3.25× smaller / 150× fewer** |
| Build Cache (`go test`) | `go test fmt encoding/{json,hex}` (`GOCACHE`) | 138.8 MB / 2,236 | **36.53 MB / 18** | **3.80× smaller / 124× fewer** |
| Large Monorepo (290 pkgs) | Warm `build` / `test` / `vet` (`8.69 GB` `1.27.4` cache) | 12.05 / 13.18 / 12.52 s | **0.167 / 0.520 / 0.276 s** | **72.1× / 25.3× / 45.3×** |
| Large Monorepo (incr.) | 1-pkg edit `go build` / `go test` / first `go vet` | 12.51 / 15.34 / 23.40 s | **0.505 / 0.880 / 9.87 s** | **24.8× / 17.4× / 2.37×** |
| Large Monorepo (`GOCACHE`) | `GOCACHE` size / total files (290 pkgs, 4 GB specs) | 8.69 GB / 8,850 | **1.99 GB / 18** | **4.37× smaller / 492× fewer** |

### Concurrency (`sync/v2`, `sync/atomic/v2`)

| Benchmark | `v1` (`sync` / `atomic`) | `v2` (`sync/v2` / `atomic/v2`) | Delta | Allocs (`v1` → `v2`) |
| :--- | ---: | ---: | :--- | :---: |
| `MapLoadMostlyHits` / `MapMixed` | 19.72 / 43.64 ns | **14.03 / 32.80 ns** | **-28.9% / -24.8%** | 0/6 B → 0/**4 B** |
| `PoolValue` (32 B struct) | 40.84 ns | **10.22 ns** | **4.00×** | 1 (32 B) → **0 (0 B)** |
| `atomic.Value` `Load` / `Store` (`int`) | 1.56 / 30.17 ns | **0.40 / 7.18 ns** | **3.90× / 4.20×** | 0/8 B → **0/0 B** |
| `atomic.Value` `CAS Mismatch` (128 B) | 84.99 ns | **17.81 ns** | **4.77×** | 1 (128 B) → **0 (0 B)** |

### Networking & HTTP (`net/http`, `net/textproto`, `net/http/server`, `net/http/httputil`)

| Benchmark | Go `1.27.4` | Illium | Delta | Allocs |
| :--- | ---: | ---: | :--- | :---: |
| `ClientServer/h1` (`1×` / `4×` / `64×`) | 80.97 / 40.77 / 105.5 µs | **14.57 / 8.14 / 15.07 µs** | **-82.0% / -80.0% / -85.7%** | 65/64/105 → **10/10/21** |
| `ClientServer/https1` (`1×` / `4×` / `64×`) | 91.82 / 179.5 / 1,753 µs | **18.90 / 29.52 / 36.85 µs** | **-79.4% / -83.6% / -97.9%** | 65/113/785 → **10/44/47** |
| `ClientServer/h2` (`1×` / `4×` / `64×`) | 115.0 / 51.10 / 56.99 µs | **39.58 / 21.17 / 19.22 µs** | **-65.6% / -58.6% / -66.3%** | 65/64/70 → **13/12/12** |
| `ServerFakeConn` (`NoKeepAlive` / `KeepAlive`) | 27.49 / 14.64 µs | **13.78 / 3.58 µs** | **-49.9% / -75.6%** | 47/22 → **15/6** |
| `ServeMux` (`SkipServe` / `Full` / `StaticPrefix`) | 42.41 / 79.26 / 0.214 µs | **9.08 / 13.26 / 0.039 µs** | **-78.6% / -83.3% / -82.0%** | 0/360/0 → **0/0/0** |
| `NewRequestSimpleURL` / `EmptyBody/Nil` | 690.9 / 539.8 ns | **417.8 / 371.2 ns** | **-39.5% / -31.2%** | 3 → **2** |
| `ReadResponseBodyCoalloc` | 2,014 ns | **1,207 ns** | **-40.1%** | 10 → **4** |
| `textproto` (`CanonicalKey` / `ReadMIMEHeaderResp`) | 90.28 / 1,348 ns | **10.84 / 640.3 ns** | **-88.0% / -52.5%** | 0/6 → **0/2** |
| `textproto` (`ReadMIMEHeader` client / server) | 5,337 / 3,683 ns | **2,195 / 1,741 ns** | **-58.9% / -52.7%** | 16 → **4** |
| `net/http/server` (`Param1Route` / `ParallelParamRoute` vs `ServeMux`) | 219.4 / 356.9 ns | **99.1 / 51.4 ns** | **-54.8% / -85.6%** | 1/2 → **0/0** |
| `httputil` (`ReverseProxyStreaming` / `CopyHeader`) | 25,466 / 17,038 ns | **1,948 / 491.0 ns** | **-92.4% / -97.1%** | 25/14 → **15/1** |

### Encoding & Formatting

#### `encoding/json` & `encoding/json/v2` (Median Latency, Marshal / Unmarshal)

| Implementation | `SmallStruct` | `TwitterStatus` | `CitmCatalog` | `GolangSource` | `CanadaGeometry` | `SyntheaFhir` |
| :--- | ---: | ---: | ---: | ---: | ---: | ---: |
| **Illium** `json/v2` | **558 / 657 ns** | **752 µs / 1.80 ms** | **868 µs / 3.58 ms** | **3.76 ms** / 7.12 ms | **888 / 951 µs** | **6.70 / 8.82 ms** |
| **Illium** `json` (`jsonv2`) | **558 / 657 ns** | 955 µs / 1.91 ms | 968 µs / 3.65 ms | 3.98 / **7.03 ms** | 914 µs / 1.05 ms | 7.23 / 11.35 ms |
| Go `1.27.4` `json/v2` | 1.47 / 2.62 µs | 2.11 / 4.09 ms | 2.93 / 8.74 ms | 12.56 / 23.42 ms | 2.01 / 3.96 ms | 21.97 / 13.73 ms |
| Go `1.27.4` `json` (`jsonv2`) | 1.49 / 2.64 µs | 2.21 / 5.45 ms | 3.05 / 10.10 ms | 12.58 / 27.14 ms | 2.02 / 4.60 ms | 23.44 / 16.89 ms |

- `CodeMarshal` / `CodeUnmarshal` (`GOEXPERIMENT=jsonv2`): Go `1.27.4` `6.48 / 14.16 ms` → **Illium** `2.45 / 4.43 ms` (`nojsonv2`: `2.32 / 4.03 ms`).

#### `encoding/base64`, `encoding/hex`, `encoding/xml` & `fmt`

| Package | Benchmark | Go `1.27.4` | Illium | Speedup / Notes |
| :--- | :--- | ---: | ---: | :--- |
| `encoding/base64` | `Encode` / `Decode` (32 KB) | 42.66 / 49.08 µs | **3.28 / 4.34 µs** | **13.0× / 11.3×** (10.0 / 10.1 GB/s, 0 allocs) |
| `encoding/hex` | `Encode` / `Decode` (4 KB) | 6,453 / 2,839 ns | **270.5 / 270.5 ns** | **23.9× / 10.5×** (15.1 / 15.1 GB/s, 0 allocs) |
| `encoding/hex` | `Encode` / `Decode` (16 KB) | 25,928 / 11,861 ns | **1,167 / 1,027 ns** | **22.2× / 11.5×** (14.0 / 16.0 GB/s, 0 allocs) |
| `encoding/hex` | `EncodeToString` (8 KB) / `DecodeString` (4 KB) | 28,222 / 3,730 ns | **6,388 / 1,117 ns** | **4.42× / 3.34×** (2→1 / 1 alloc) |
| `encoding/hex` | `Dump` (1 KB / 16 KB) | 21,270 / 328,255 ns | **2,233 / 30,875 ns** | **9.53× / 10.6×** (3 → **1 alloc**) |
| `encoding/hex` | `Dumper` (4 KB) | 38,917 ns | **1,689 ns** | **23.0×** (2.42 GB/s, 1 alloc) |
| `encoding/xml` | `Marshal` / `Unmarshal` / `EscapeTextPlain` | 9.27 / 21.55 / 12.29 µs | **1.02 / 4.09 / 0.245 µs** | **9.06× / 5.27× / 50.2×** |
| `fmt` | `SprintfEmpty` / `SprintfInt` / `SprintfSliceInt` | 16.51 / 36.55 / 1,072 ns | **3.17 / 15.14 / 110.8 ns** | **5.21× / 2.41× / 9.68×** |

---

## Notes & Policy

None of the commits will be merged upstream because I cannot guarantee the quality of my code and I do not have time 
to wait for the PR queue.

Want to set it up in Actions? We'll be releasing an action soon so you can seamlessly migrate to our fork. Until then, 
you can check out the examples in my project, which are licensed under the MPL-2.0 license. Once released as a release, 
it will be licensed under the Apache-2.0 license.

Before reporting an issue, you should confirm whether the problem originated with us or our upstream. You should not report 
bugs caused by us to our upstream.

We use streaming version updates, meaning we merge whatever our upstream updates in the master branch. 
We do not maintain LTS versions.

## Download and Install

### Binary Distributions

Official binary distributions are available at https://github.com/404Setup/go/releases.

### Install From Source

If a binary distribution is not available for your combination of
operating system and architecture, visit
https://go.dev/doc/install/source
for source installation instructions.
