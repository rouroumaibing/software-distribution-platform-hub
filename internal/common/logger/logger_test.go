package logger

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/klog/v2"
)

// O-35：JSON 模式下 klog 行必须改写为单行 JSON，且 Warning 不得因
// oneOutput=false 的 fallthrough 重复投递（file[Warning]+file[Info] 同 writer）。
func TestJSONLineWriter_KlogWarningSingleEmission(t *testing.T) {
	t.Setenv("LOG_FORMAT", "json")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	klog.SetOutput(&jsonLineWriter{out: w, component: "hub"})
	// 复刻 Init 的 JSON 语义（flags 绑定 klog 全局状态）。
	fs := klogFlagSetForTest()
	_ = fs.Set("one_output", "true")
	klog.LogToStderr(false)
	klog.Warning("collector probe")
	klog.Flush()

	w.Close()
	buf := make([]byte, 8192)
	n, _ := r.Read(buf)
	out := string(buf[:n])
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 1 {
		t.Fatalf("klog warning must emit exactly one JSON line, got %d: %q", len(lines), out)
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatalf("not JSON: %q (%v)", lines[0], err)
	}
	if rec["level"] != "warn" || rec["msg"] != "collector probe" || rec["component"] != "hub" {
		t.Fatalf("unexpected record: %v", rec)
	}
}

// klog 文本行 → JSON 记录的字段映射：severity 前缀 + header file:line 尾巴。
func TestRenderJSONLine_FieldMapping(t *testing.T) {
	line := "W1206 15:37:47.493934   80316 run/service/timeout.go:42] sweep skipped"
	var rec map[string]any
	if err := json.Unmarshal(renderJSONLine("hub", []byte(line)), &rec); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	if rec["level"] != "warn" {
		t.Fatalf("level = %v, want warn", rec["level"])
	}
	if rec["msg"] != "sweep skipped" {
		t.Fatalf("msg = %v", rec["msg"])
	}
	if rec["scope"] != "run/service/timeout.go:42" {
		t.Fatalf("scope = %v", rec["scope"])
	}
	if rec["component"] != "hub" || rec["time"] == "" {
		t.Fatalf("component/time missing: %v", rec)
	}
}

// 无 klog 头的行（采集侧容错）→ msg 保原文、scope 空、不丢行。
func TestRenderJSONLine_UnparsableFallback(t *testing.T) {
	var rec map[string]any
	if err := json.Unmarshal(renderJSONLine("hub", []byte("plain text without header")), &rec); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	if rec["msg"] != "plain text without header" || rec["level"] != "info" || rec["scope"] != "" {
		t.Fatalf("unexpected record: %v", rec)
	}
}

// 测试辅助：本包 Init 同款私有 flagset（klog flags 绑定全局状态）。
func klogFlagSetForTest() *flag.FlagSet {
	fs := flag.NewFlagSet("klog-test", flag.ContinueOnError)
	klog.InitFlags(fs)
	return fs
}

// LOG_FILE：stderr（kubectl logs 采集）与文件（运维 exec 侧）双写都拿到
// 同一条 JSON 记录；目录不存在时自动创建。
func TestLogFile_DualWrite(t *testing.T) {
	t.Setenv("LOG_FORMAT", "json")
	dir := t.TempDir()
	file := filepath.Join(dir, "nested", "hub.log")
	t.Setenv("LOG_FILE", file)

	Init()
	defer Flush()
	Info("dual write probe")
	Flush()

	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("log file not written: %v", err)
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(data))), &rec); err != nil {
		t.Fatalf("file content not a JSON line: %q (%v)", data, err)
	}
	if rec["msg"] != "dual write probe" || rec["component"] != "hub" {
		t.Fatalf("unexpected file record: %v", rec)
	}
}
