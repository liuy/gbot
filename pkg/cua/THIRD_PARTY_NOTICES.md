# Third-party notices

## cua engine (pkg/cua/engine, pkg/skills/bundled/cua)

Portions of this repository's Windows desktop-automation engine are ported
from [trycua/cua](https://github.com/trycua/cua) `libs/cua-driver`
(Rust crates `uia`, `win32`, `input`, `capture`, `launch`, `tools` and their
Rust sources), taken at upstream commit `0b7a14ae`.

That code is licensed under the MIT License:

```
MIT License

Copyright (c) 2025 Cua AI, Inc.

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
```

Upstream credits this code carries for the ported crates:

- **Cua AI, Inc.** — the `libs/cua-driver` project itself.
- **Interface-Agent** (Copyright (c) 2024 Francesco Bonacci) — the
  UIA/Win32/tool scaffolding the driver's Windows crates build on.
- **trope-cua** (Copyright (c) 2026 Victor Vannara) — the input/tool paths
  the driver's Windows crates build on.

Go port notes: the port is line-by-line per file (see `pkg/cua/engine`),
preserving the upstream algorithms, refusals and error texts; deviations are
listed in the engine package docs.

## Windows SDK headers (pkg/cua/engine/uia/testdata)

`UIAutomationClient.h`, `ShObjIdl_core.h`, `ObjIdl.h`, `ShlGuid.h` and
`propkey.h` under `pkg/cua/engine/uia/testdata/` (about 74,000 lines) are
copies of the Windows SDK 10.0.16299.0 header files. Copyright (c) Microsoft
Corporation. All rights reserved.

They are generator input only: `pkg/cua/uia-gen` parses them on Linux to derive
the COM vtable layer (`pkg/cua/engine/uia/vt_gen.go` and
`pkg/cua/engine/launch/vt_gen.go`). Nothing compiles or ships them — as
`testdata/` they are in neither the binary nor the installer.

They are not MIT-licensed and the notice above does not cover them. The
[Windows SDK license terms](https://learn.microsoft.com/en-us/legal/microsoft-sdk/windows-sdk-license)
grant redistribution rights only for "Distributable Code" — the files the
SDK lists in its REDIST.TXT — and these headers are not on that list.
Redistribute them only under a separate right to do so.
