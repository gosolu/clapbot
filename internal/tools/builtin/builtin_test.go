package builtin

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestBuiltinTools(t *testing.T) {
	tmp := t.TempDir()
	ctx := context.Background()

	// 1. Write file
	targetFile := filepath.Join(tmp, "sub", "test.txt")
	writeTool := WriteFile()
	res, err := writeTool.Call(ctx, json.RawMessage(`{"path":"`+targetFile+`","content":"hello world"}`))
	if err != nil || res.IsError {
		t.Fatalf("write_file failed: %v, text=%s", err, res.Text())
	}

	// 2. Read file (default numbered lines + raw mode)
	readTool := ReadFile()
	res, err = readTool.Call(ctx, json.RawMessage(`{"path":"`+targetFile+`"}`))
	if err != nil || res.IsError || res.Text() != "1\thello world" {
		t.Fatalf("read_file failed: %v, text=%q", err, res.Text())
	}
	res, err = readTool.Call(ctx, json.RawMessage(`{"path":"`+targetFile+`","line_numbers":false}`))
	if err != nil || res.IsError || res.Text() != "hello world" {
		t.Fatalf("read_file raw failed: %v, text=%q", err, res.Text())
	}

	// 3. List dir
	listTool := ListDir()
	res, err = listTool.Call(ctx, json.RawMessage(`{"path":"`+tmp+`"}`))
	if err != nil || res.IsError || !strings.Contains(res.Text(), "sub") {
		t.Fatalf("list_dir failed: %v, text=%s", err, res.Text())
	}

	// 4. Shell
	shellTool := Shell()
	res, err = shellTool.Call(ctx, json.RawMessage(`{"command":"echo 'hello shell'"}`))
	if err != nil || res.IsError || !strings.Contains(res.Text(), "hello shell") {
		t.Fatalf("shell failed: %v, text=%s", err, res.Text())
	}

	// 5. Edit file
	editTool := EditFile()
	res, err = editTool.Call(ctx, json.RawMessage(`{"path":"`+targetFile+`","old_string":"world","new_string":"gopher"}`))
	if err != nil || res.IsError {
		t.Fatalf("edit_file failed: %v, text=%s", err, res.Text())
	}
	res, _ = readTool.Call(ctx, json.RawMessage(`{"path":"`+targetFile+`","line_numbers":false}`))
	if res.Text() != "hello gopher" {
		t.Fatalf("expected 'hello gopher', got %q", res.Text())
	}

	// 6. Sandboxing with WithBaseDir
	sandboxedDir := filepath.Join(tmp, "sandbox")
	_ = os.MkdirAll(sandboxedDir, 0755)
	sandboxedTools := NewFilesystem(sandboxedDir)
	sbRead := sandboxedTools[0]

	// Try reading outside sandbox
	_, err = sbRead.Call(ctx, json.RawMessage(`{"path":"`+targetFile+`"}`))
	if err == nil {
		t.Fatal("expected sandboxed read outside baseDir to fail")
	}
	if !strings.Contains(err.Error(), "outside allowed directory") {
		t.Fatalf("expected 'outside allowed directory' error, got %v", err)
	}

	// Try reading a directory
	_, err = readTool.Call(ctx, json.RawMessage(`{"path":"`+tmp+`"}`))
	if err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Fatalf("expected 'is a directory' error, got %v", err)
	}

	// Try reading via symlink pointing outside sandbox
	symlinkPath := filepath.Join(sandboxedDir, "symlink_leak.txt")
	if symErr := os.Symlink(targetFile, symlinkPath); symErr == nil {
		_, err = sbRead.Call(ctx, json.RawMessage(`{"path":"`+symlinkPath+`"}`))
		if err == nil {
			t.Fatal("expected symlink escape read to fail")
		}
		if !strings.Contains(err.Error(), "outside allowed directory") {
			t.Fatalf("expected outside allowed directory error, got %v", err)
		}
	}

	// Verify annotations
	if !readTool.Spec().Annotations.ReadOnly {
		t.Fatal("read_file should be ReadOnly")
	}
	if !writeTool.Spec().Annotations.Destructive {
		t.Fatal("write_file should be Destructive")
	}
	if !editTool.Spec().Annotations.Destructive {
		t.Fatal("edit_file should be Destructive")
	}
	if !shellTool.Spec().Annotations.Destructive || !shellTool.Spec().Annotations.Sequential {
		t.Fatal("shell should be Destructive and Sequential")
	}
}

func TestReadFileUTF8Truncation(t *testing.T) {
	tmp := t.TempDir()
	targetFile := filepath.Join(tmp, "utf8_test.txt")
	// "你好世界！" = 5 chars * 3 bytes = 15 bytes
	if err := os.WriteFile(targetFile, []byte("你好世界！"), 0644); err != nil {
		t.Fatal(err)
	}

	readTool := ReadFile(WithMaxFileSize(8))
	res, err := readTool.Call(context.Background(), json.RawMessage(`{"path":"`+targetFile+`"}`))
	if err != nil || res.IsError {
		t.Fatalf("read_file failed: %v", err)
	}

	txt := res.Text()
	if !utf8.ValidString(txt) {
		t.Fatalf("read_file result contains invalid UTF-8: %q", txt)
	}
	expected := "1\t你好\n...[truncated]"
	if txt != expected {
		t.Fatalf("got %q, want %q", txt, expected)
	}
}

func TestDynamicDirResolvers(t *testing.T) {
	type dirKey struct{}

	defaultDir := t.TempDir()
	sessionDir := t.TempDir()

	if err := os.WriteFile(filepath.Join(defaultDir, "note.txt"), []byte("from-default"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessionDir, "note.txt"), []byte("from-session"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(defaultDir, "secret.txt"), []byte("default-only"), 0644); err != nil {
		t.Fatal(err)
	}

	resolveDir := func(ctx context.Context) string {
		dir, _ := ctx.Value(dirKey{}).(string)
		return dir
	}

	fsTools := NewFilesystem(defaultDir, WithBaseDirFunc(resolveDir))
	readTool := fsTools[0]
	shellTool := Shell(WithWorkDir(defaultDir), WithWorkDirFunc(resolveDir))

	// Without dynamic override, falls back to static defaultDir.
	res, err := readTool.Call(context.Background(), json.RawMessage(`{"path":"note.txt","line_numbers":false}`))
	if err != nil || res.Text() != "from-default" {
		t.Fatalf("fallback read failed: err=%v, text=%q", err, res.Text())
	}

	// With dynamic override, reads from sessionDir and blocks escaping to defaultDir.
	sessCtx := context.WithValue(context.Background(), dirKey{}, sessionDir)
	res, err = readTool.Call(sessCtx, json.RawMessage(`{"path":"note.txt","line_numbers":false}`))
	if err != nil || res.Text() != "from-session" {
		t.Fatalf("session read failed: err=%v, text=%q", err, res.Text())
	}
	if _, err := readTool.Call(sessCtx, json.RawMessage(`{"path":"`+filepath.Join(defaultDir, "secret.txt")+`"}`)); err == nil {
		t.Fatal("expected read outside dynamic sessionDir to fail")
	}

	// Shell runs in dynamic workDir when provided.
	res, err = shellTool.Call(sessCtx, json.RawMessage(`{"command":"pwd"}`))
	if err != nil {
		t.Fatalf("shell pwd failed: %v", err)
	}
	gotWD, err := filepath.EvalSymlinks(strings.TrimSpace(res.Text()))
	if err != nil {
		gotWD = strings.TrimSpace(res.Text())
	}
	wantWD, err := filepath.EvalSymlinks(sessionDir)
	if err != nil {
		wantWD = sessionDir
	}
	if gotWD != wantWD {
		t.Fatalf("shell workDir = %q, want %q", gotWD, wantWD)
	}
}

func TestReadFileRangesBinaryAndExtraReadDirs(t *testing.T) {
	ws := t.TempDir()
	spillDir := t.TempDir()
	ctx := context.Background()

	// Multi-line file in workspace
	lines := []string{"alpha", "beta", "gamma", "delta", "epsilon"}
	multiPath := filepath.Join(ws, "lines.txt")
	if err := os.WriteFile(multiPath, []byte(strings.Join(lines, "\n")+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	// Binary file
	binPath := filepath.Join(ws, "data.bin")
	if err := os.WriteFile(binPath, []byte{0x89, 0x50, 0x00, 0x47}, 0644); err != nil {
		t.Fatal(err)
	}
	// Spill file outside workspace
	spillFile := filepath.Join(spillDir, "sess1", "call1.txt")
	if err := os.MkdirAll(filepath.Dir(spillFile), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(spillFile, []byte("spill line 1\nspill line 2\n"), 0644); err != nil {
		t.Fatal(err)
	}

	readTool := ReadFile(WithBaseDir(ws), WithExtraReadDirs(spillDir))
	writeTool := WriteFile(WithBaseDir(ws), WithExtraReadDirs(spillDir))

	// Slice offset=2, limit=2
	res, err := readTool.Call(ctx, json.RawMessage(`{"path":"lines.txt","offset":2,"limit":2}`))
	if err != nil {
		t.Fatalf("read_file slice: %v", err)
	}
	if !strings.Contains(res.Text(), "2\tbeta\n3\tgamma") || !strings.Contains(res.Text(), "pass offset=4") {
		t.Fatalf("unexpected slice output: %q", res.Text())
	}

	// Binary file rejected cleanly
	if _, err := readTool.Call(ctx, json.RawMessage(`{"path":"data.bin"}`)); err == nil || !strings.Contains(err.Error(), "binary") {
		t.Fatalf("expected binary file error, got %v", err)
	}

	// Spill file readable via ExtraReadDirs, but write_file still denied
	res, err = readTool.Call(ctx, json.RawMessage(`{"path":"`+spillFile+`","offset":2,"limit":1}`))
	if err != nil || !strings.Contains(res.Text(), "2\tspill line 2") {
		t.Fatalf("expected spill file read to succeed, err=%v text=%q", err, res.Text())
	}
	if _, err := writeTool.Call(ctx, json.RawMessage(`{"path":"`+spillFile+`","content":"nope"}`)); err == nil {
		t.Fatalf("expected write_file to spillDir outside workspace to be denied")
	}
}

func TestEditFileReplaceAllAndLineSummary(t *testing.T) {
	ws := t.TempDir()
	ctx := context.Background()
	p := filepath.Join(ws, "sample.go")
	if err := os.WriteFile(p, []byte("line1\nfoo = 1\nbar = foo\n"), 0644); err != nil {
		t.Fatal(err)
	}

	editTool := EditFile(WithBaseDir(ws))
	// Non-unique fails without replace_all
	if _, err := editTool.Call(ctx, json.RawMessage(`{"path":"sample.go","old_string":"foo","new_string":"baz"}`)); err == nil {
		t.Fatalf("expected non-unique edit to fail")
	}
	// replace_all succeeds
	res, err := editTool.Call(ctx, json.RawMessage(`{"path":"sample.go","old_string":"foo","new_string":"baz","replace_all":true}`))
	if err != nil || !strings.Contains(res.Text(), "2 replacements") {
		t.Fatalf("replace_all failed: err=%v text=%q", err, res.Text())
	}
	// Unique edit reports line number
	res, err = editTool.Call(ctx, json.RawMessage(`{"path":"sample.go","old_string":"line1","new_string":"header"}`))
	if err != nil || !strings.Contains(res.Text(), "line 1") {
		t.Fatalf("unique edit failed: err=%v text=%q", err, res.Text())
	}
}

func TestGlobAndGrepTools(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	ctx := context.Background()

	mustWrite := func(rel, content string) {
		full := filepath.Join(ws, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("a.go", "package main\nfunc Hello() {}\n")
	mustWrite("pkg/sub/b.go", "package sub\n// hello world\nfunc World() {}\n")
	mustWrite("pkg/sub/readme.md", "# Hello Docs\n")
	mustWrite(".git/HEAD", "ref: refs/heads/main\n")
	mustWrite("bin.dat", "hello\x00world")
	_ = os.WriteFile(filepath.Join(outside, "leak.go"), []byte("hello leak\n"), 0644)
	_ = os.Symlink(filepath.Join(outside, "leak.go"), filepath.Join(ws, "symlink.go"))

	globTool := Glob(WithBaseDir(ws))
	grepTool := Grep(WithBaseDir(ws))

	if !globTool.Spec().Annotations.ReadOnly || !grepTool.Spec().Annotations.ReadOnly {
		t.Fatalf("glob and grep must be marked ReadOnly")
	}

	// Recursive glob excludes .git and symlink escape
	res, err := globTool.Call(ctx, json.RawMessage(`{"pattern":"**/*.go"}`))
	if err != nil {
		t.Fatalf("glob **/*.go: %v", err)
	}
	if res.Text() != "a.go\npkg/sub/b.go" {
		t.Fatalf("unexpected glob output: %q", res.Text())
	}

	// Grep case-insensitive + glob filter skips binary & symlink
	res, err = grepTool.Call(ctx, json.RawMessage(`{"pattern":"hello","case_insensitive":true,"glob":"*.go"}`))
	if err != nil {
		t.Fatalf("grep content: %v", err)
	}
	if !strings.Contains(res.Text(), "a.go:2:func Hello() {}") || !strings.Contains(res.Text(), "pkg/sub/b.go:2:// hello world") {
		t.Fatalf("unexpected grep output: %q", res.Text())
	}
	if strings.Contains(res.Text(), "symlink.go") || strings.Contains(res.Text(), "bin.dat") || strings.Contains(res.Text(), "readme.md") {
		t.Fatalf("grep leaked excluded file: %q", res.Text())
	}

	// Grep files_with_matches
	res, err = grepTool.Call(ctx, json.RawMessage(`{"pattern":"Hello","output_mode":"files_with_matches"}`))
	if err != nil {
		t.Fatalf("grep files_with_matches: %v", err)
	}
	if res.Text() != "a.go\npkg/sub/readme.md" {
		t.Fatalf("unexpected files_with_matches output: %q", res.Text())
	}

	// Grep count
	res, err = grepTool.Call(ctx, json.RawMessage(`{"pattern":"func","output_mode":"count"}`))
	if err != nil {
		t.Fatalf("grep count: %v", err)
	}
	if !strings.Contains(res.Text(), "a.go:1") || !strings.Contains(res.Text(), "pkg/sub/b.go:1") {
		t.Fatalf("unexpected count output: %q", res.Text())
	}

	// Grep context_lines
	res, err = grepTool.Call(ctx, json.RawMessage(`{"pattern":"World","path":"pkg/sub/b.go","context_lines":1}`))
	if err != nil {
		t.Fatalf("grep context: %v", err)
	}
	if !strings.Contains(res.Text(), "pkg/sub/b.go:2-// hello world") || !strings.Contains(res.Text(), "pkg/sub/b.go:3:func World() {}") {
		t.Fatalf("unexpected context output: %q", res.Text())
	}
}

func TestShellTimeoutAndCappedBuffer(t *testing.T) {
	shellTool := Shell()
	// Short timeout triggers cleanly without hanging on child process.
	_, err := shellTool.Call(context.Background(), json.RawMessage(`{"command":"sleep 10","timeout_seconds":1}`))
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout error, got %v", err)
	}

	// Capped buffer caps output while reporting full write length.
	cb := &cappedBuffer{limit: 10}
	n, err := cb.Write([]byte("0123456789abcdef"))
	if err != nil || n != 16 {
		t.Fatalf("cappedBuffer.Write = (%d, %v), want (16, nil)", n, err)
	}
	if !strings.HasPrefix(cb.String(), "0123456789") || !strings.Contains(cb.String(), "capped") {
		t.Fatalf("unexpected cappedBuffer.String(): %q", cb.String())
	}
}
