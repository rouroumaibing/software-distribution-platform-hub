// Package logger provides the hub's shared logging setup, ported from the
// legacy go-devops-gin service so both control planes follow one operational
// convention: klog for structured, leveled output with optional lumberjack
// rotation to a file.
//
// Configuration comes from the environment:
//   - LOG_FILE: if set, logs rotate to this file via lumberjack; otherwise they
//     go to stderr (suitable for container stdout capture).
//   - LOG_LEVEL: silent | error | warn | info | debug → klog verbosity (-v).
//   - LOG_FORMAT: text (default) | json. JSON 模式是 O-35 的统一采集 schema：
//     单行 JSON {"time","level","component","scope","msg"}，time=RFC3339、
//     scope=klog 头部的 file:line（采集侧可聚合成包路径）。runner 侧
//     pkg/logging 保持同 schema（component=runner）。trace_id 为预留字段：
//     运行级关联 ID 尚无统一注入点，缺省不输出。
package logger

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/natefinch/lumberjack.v2"
	"k8s.io/klog/v2"
)

// Init wires klog's output and verbosity from the environment. It must be
// called once at process start, before any log line is emitted.
func Init() {
	// Use a private flagset so klog's flags don't collide with gin's or the
	// global CommandLine flagset (which may already be initialized).
	fs := flag.NewFlagSet("klog", flag.ContinueOnError)
	klog.InitFlags(fs)

	jsonOut := strings.EqualFold(os.Getenv("LOG_FORMAT"), "json")

	if jsonOut {
		// one_output=false（klog 默认）会让 Warning/Error 经 fallthrough 依次
		// 写 file[当前档] 与 file[Info]——SetOutput 把所有档都指向同一 writer，
		// 每条日志即重复两行；one_output=true 恢复单投递（flags 绑定 klog
		// 全局状态，任意 flagset 上设置都生效）。
		_ = fs.Set("one_output", "true")
	}

	if lf := os.Getenv("LOG_FILE"); lf != "" {
		if err := os.MkdirAll(filepath.Dir(lf), 0o755); err != nil {
			fmt.Fprintf(os.Stderr, "logger: mkdir %s failed: %v — logs stay on stderr only\n", filepath.Dir(lf), err)
		}
		// 文件轮转走 lumberjack（50MB×20×28d 压缩）；stderr 始终保留——
		// kubectl logs 与部署链日志探针都以 stdout 采集为准，落盘文件是
		// 运维 exec 侧的补充通道（双写，任一侧故障不影响另一侧）。
		w := &lumberjack.Logger{
			Filename:   lf,
			MaxSize:    50, // MB per file
			MaxBackups: 20,
			MaxAge:     28, // days
			Compress:   true,
		}
		out := io.MultiWriter(stderrWriter{}, w)
		if jsonOut {
			klog.SetOutput(&jsonLineWriter{out: out, component: "hub"})
		} else {
			klog.SetOutput(out)
		}
		// SetOutput 只换 output 目标；toStderr 仍 true 会绕过 writer 直写
		// stderr——文件模式（无论 JSON 与否）都必须 LogToStderr(false)。
		klog.LogToStderr(false)
		// one_output=false（klog 默认）会让 Warning/Error 经 fallthrough 依次
		// 写 file[当前档] 与 file[Info]——两档都指向同一 writer 时每条日志
		// 重复两行；one_output=true 恢复单投递。
		_ = fs.Set("one_output", "true")
	} else if jsonOut {
		// 无 LOG_FILE 时 klog 默认直写 stderr；JSON 模式必须经包装器改写行格式，
		// 否则容器 stdout 采集到的是 klog 文本头。
		klog.SetOutput(&jsonLineWriter{out: os.Stderr, component: "hub"})
	}
	if jsonOut {
		// SetOutput 只换 output 目标；toStderr 仍 true 会绕过 writer 直写
		// stderr——必须同时 LogToStderr(false) 才真正走 JSON 包装器。
		klog.LogToStderr(false)
	}

	if lvl := os.Getenv("LOG_LEVEL"); lvl != "" {
		_ = fs.Set("v", levelToV(lvl))
	}
}

// levelToV maps the hub's human log level onto klog's numeric -v verbosity.
func levelToV(level string) string {
	switch level {
	case "debug", "info":
		return "4"
	case "warn", "warning":
		return "2"
	case "error":
		return "1"
	default:
		return "0"
	}
}

// Info logs at info level.
func Info(args ...any) { klog.Info(args...) }

// Infof logs a formatted info line.
func Infof(format string, args ...any) { klog.Infof(format, args...) }

// Warn logs at warning level.
func Warn(args ...any) { klog.Warning(args...) }

// Warnf logs a formatted warning line.
func Warnf(format string, args ...any) { klog.Warningf(format, args...) }

// Error logs at error level.
func Error(args ...any) { klog.Error(args...) }

// Errorf logs a formatted error line.
func Errorf(format string, args ...any) { klog.Errorf(format, args...) }

// Fatal logs at error level and exits the process.
func Fatal(args ...any) { klog.Fatal(args...) }

// Fatalf logs a formatted error line and exits the process.
func Fatalf(format string, args ...any) { klog.Fatalf(format, args...) }

// Flush flushes any buffered log lines. Call before process exit.
func Flush() { klog.Flush() }

// jsonLineWriter wraps a writer and rewrites each klog-formatted line into
// the O-35 single-line JSON schema. Severity is recovered from the leading
// klog I/W/E/F prefix; scope comes from the header's file:line tail.
type jsonLineWriter struct {
	out       writer
	component string
}

// writer is the minimal io.Writer surface jsonLineWriter needs (keeps the
// struct testable without lumberjack).
type writer interface {
	Write(p []byte) (int, error)
}

// stderrWriter reads os.Stderr fresh on every write — a static capture
// would pin the process-start stderr and defeat os.Stderr swapping (tests).
type stderrWriter struct{}

func (stderrWriter) Write(p []byte) (int, error) { return os.Stderr.Write(p) }

func (w *jsonLineWriter) Write(p []byte) (int, error) {
	if _, err := w.out.Write(renderJSONLine(w.component, p)); err != nil {
		return 0, err
	}
	return len(p), nil
}

// renderJSONLine converts one klog text line into the unified JSON schema.
// Unparsable lines fall back to level=info with the raw text as msg — 采集侧
// 宁可收到宽松字段也不能丢行。
func renderJSONLine(component string, line []byte) []byte {
	text := strings.TrimSpace(string(line))
	level := "info"
	if len(text) >= 1 {
		switch text[0] {
		case 'I':
			level = "info"
		case 'W':
			level = "warn"
		case 'E', 'F':
			level = "error"
		}
	}
	msg, scope := splitKlogLine(text)
	rec := map[string]string{
		"time":      time.Now().UTC().Format(time.RFC3339),
		"level":     level,
		"component": component,
		"scope":     scope,
		"msg":       msg,
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return []byte(text + "\n")
	}
	return append(b, '\n')
}

// splitKlogLine peels the klog header (Lmmdd hh:mm:ss.uuuuuu threadid file:line]
// ...) off and recovers the caller scope from the file:line tail.
func splitKlogLine(text string) (msg, scope string) {
	idx := strings.Index(text, "] ")
	if idx < 0 {
		return text, ""
	}
	header := text[:idx]
	rest := text[idx+2:]
	// header tail after the last space = "file:line]"
	if sp := strings.LastIndex(header, " "); sp >= 0 {
		scope = strings.TrimSuffix(header[sp+1:], "]")
	}
	return rest, scope
}
