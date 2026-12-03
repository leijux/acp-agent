# 上游 issue：mvdan/sh `Runner.Run` panics on Windows exit codes ≥ 256

> **已上报**：https://github.com/mvdan/sh/issues/1481（2026-12-02，open）。
> 仓库里留这份是为了以后复查「我们已经上报过、也自己兜住了」。
>
> **结论（2026-12-02 实测）**：最新发布版 v3.15.0（2026-12-01）仍未修。
> `interp/handler.go:235` 的 `ExitStatus(err.ExitCode())` 与 `interp/api.go:369-371`
> 的 `e.code = uint8(es)` 都还在，panic 断言在 `interp/api.go:1373`。
> 实测矩阵（windows/amd64, go1.27.3，同一份 40 行程序）：
> `cmd /c exit 256` → v3.12.0 静默 `exit status 0`；v3.13.1 / v3.14.1 / v3.15.0 均 panic。
> 第二触发点（handler 返回 `interp.ExitStatus(0)`）在 v3.15.0 同样 panic。
>
> 本地已自保：`internal/tools/shell_builtin.go` 的 `normalizeExecErr`
> （见 docs/tools.md「退出码只有低 8 位」），升级 mvdan/sh 后仍要保留。
> 复现代码见本文末尾，本机 `tmp/repro315/` 里也有一份（`tmp/` 不进仓库）。

---

> 以下是上报原文（行号按 v3.15.0）。

**Title:** interp: DefaultExecHandler truncates 32-bit Windows exit codes, so `cmd /c exit 256` panics in Runner.Run

## Environment

- mvdan.cc/sh/v3 **v3.15.0** (latest release; also reproduced on v3.14.1 and v3.13.1)
- windows/amd64, go1.27.3

## Summary

`DefaultExecHandler` converts a child's exit code with `ExitStatus(err.ExitCode())`
(`interp/handler.go:235`), but `ExitStatus` is a `uint8` (`interp/api.go:1238`) and Windows
exit codes are 32-bit. Any non-zero code that is a multiple of 256 (`256`, `512`,
`0xC0000000`, …) truncates to `ExitStatus(0)`: a **non-nil error whose code is zero**.

`exitStatus.fromHandlerError` (`interp/api.go:369-371`) accepts it as-is:

```go
} else if es, ok := errors.AsType[ExitStatus](err); ok {
	e.err = err          // non-nil
	e.code = uint8(es)   // 0
}
```

so `Runner.Run` ends in the state its own doc comment forbids (api.go:305-309, "err holds
the error information for a non-zero exit status code") and trips the assertion at
`interp/api.go:1373`:

```
panic: ended up with a non-nil exitStatus.err but a zero exitStatus.code
```

The panic happens on the goroutine that called `Runner.Run`, so any program that shells
out in-process (editors, agents, REPLs, CI runners) loses the whole process to a
user-supplied `cmd /c exit 256`. Note `waitStatus` is a no-op on Windows/Plan9 (as the
comment right above says), so *every* Windows exit goes through this truncating path.

## Minimal repro (Windows)

```go
package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/interp"
	"mvdan.cc/sh/v3/syntax"
)

func main() {
	for _, script := range []string{`cmd /c exit 256`, `cmd /c exit 512`, `cmd /c exit 768`} {
		file, _ := syntax.NewParser().Parse(strings.NewReader(script), "")
		r, _ := interp.New(
			interp.StdIO(nil, os.Stdout, os.Stderr),
			interp.Env(expand.ListEnviron(os.Environ()...)),
		)
		fmt.Println(script, "=>", r.Run(context.Background(), file))
	}
}
```

```
panic: ended up with a non-nil exitStatus.err but a zero exitStatus.code
goroutine 1 [running]:
mvdan.cc/sh/v3/interp.(*Runner).Run(...)
	mvdan.cc/sh/v3@v3.15.0/interp/api.go:1373
main.main()
```

Same 40-line program across versions, windows/amd64 go1.27.3:

| version | `cmd /c exit 256` | notes |
|---|---|---|
| v3.12.0 | `run: exit status 0` | failure reported as success |
| v3.13.1 | panic | |
| v3.14.1 | panic | |
| **v3.15.0** | **panic** | latest release |

`cmd /c exit 300` does not panic but silently reports `44` (plain uint8 truncation:
wrong code, but the invariant still holds). `cmd /c exit 3` is fine.

## Second trigger (not Windows-specific)

Any `ExecHandlerFunc` that returns `interp.ExitStatus(0)` instead of `nil` hits the same
panic — an easy mistake, since the zero code is a perfectly reasonable-looking value:

```go
r, _ := interp.New(interp.ExecHandler(func(ctx context.Context, args []string) error {
	return interp.ExitStatus(0) // "the command succeeded"
}))
r.Run(context.Background(), file) // panic: ended up with a non-nil exitStatus.err but a zero exitStatus.code
```

The handler contract says returning nil means a zero exit status, so this is caller error
— but a library shouldn't panic the whole process over it. (For what it's worth,
`interp.Exit(256)` returning nil is consistent with bash's modulo-256 semantics and I'm
not counting that as a bug.)

## Suggested fix

Two independent hardening points; either alone stops the panic, both are cheap.

**A. Don't let a truncation turn failure into zero** (`interp/handler.go:224-235`):

```go
case *exec.ExitError:
	if status, ok := err.Sys().(waitStatus); ok && status.Signaled() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ExitStatus(128 + status.Signal())
	}
	// Windows and Plan9 exit codes are full 32-bit values while ExitStatus
	// is a POSIX 8-bit status. A non-zero code must never truncate to 0
	// (= success, and a non-nil error with a zero code panics Runner.Run).
	if code := uint8(err.ExitCode()); code != 0 {
		return ExitStatus(code)
	}
	return ExitStatus(1)
```

On Unix this is a no-op: `WEXITSTATUS` already yields 0-255, and a zero code never
reaches that branch for a `*exec.ExitError`.

**B. Treat `ExitStatus(0)` as success** (`interp/api.go`, `fromHandlerError`):

```go
} else if es, ok := errors.AsType[ExitStatus](err); ok {
	if code := uint8(es); code != 0 {
		e.err = err
		e.code = code
	}
	// ExitStatus(0) == success; leave the zero value alone instead of
	// building the state that Runner.Run asserts against.
```

## Why it matters

Windows is a first-class target here (`waitStatus` no-op, `LookPathDir` PATHEXT
handling, `runScriptENOEXEC`). Every Windows program that runs user commands through
this interpreter is one `cmd /c exit 256` away from a crash, and the caller-side
workaround is bad: wrapping `DefaultExecHandler` lets you survive the panic, but the
original exit code is already gone by then (256/512/0xC0000000 all look like success).

Happy to send a PR or test a patch on Windows.
