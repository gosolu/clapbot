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

	// 2. Read file
	readTool := ReadFile()
	res, err = readTool.Call(ctx, json.RawMessage(`{"path":"`+targetFile+`"}`))
	if err != nil || res.IsError || res.Text() != "hello world" {
		t.Fatalf("read_file failed: %v, text=%s", err, res.Text())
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
	res, _ = readTool.Call(ctx, json.RawMessage(`{"path":"`+targetFile+`"}`))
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
	expected := "你好\n...[truncated]"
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
	res, err := readTool.Call(context.Background(), json.RawMessage(`{"path":"note.txt"}`))
	if err != nil || res.Text() != "from-default" {
		t.Fatalf("fallback read failed: err=%v, text=%q", err, res.Text())
	}

	// With dynamic override, reads from sessionDir and blocks escaping to defaultDir.
	sessCtx := context.WithValue(context.Background(), dirKey{}, sessionDir)
	res, err = readTool.Call(sessCtx, json.RawMessage(`{"path":"note.txt"}`))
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
