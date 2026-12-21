// Package builtin provides common built-in tools for agents:
// read_file, write_file, edit_file, list_dir, glob, grep, and shell.
package builtin

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/gosolu/react"
	"github.com/gosolu/react/pkg/utf8util"
)

// Option configures builtin tools.
type Option func(*config)

type config struct {
	baseDir       string
	baseDirFunc   func(context.Context) string
	extraReadDirs []string
	maxFileSize   int64
	timeout       time.Duration
	workDir       string
	workDirFunc   func(context.Context) string
}

// WithBaseDir confines file operations to paths within dir.
func WithBaseDir(dir string) Option {
	return func(c *config) { c.baseDir = dir }
}

// WithBaseDirFunc dynamically resolves the allowed base directory per call from ctx.
// When fn returns an empty string, the static base directory from WithBaseDir is used.
func WithBaseDirFunc(fn func(context.Context) string) Option {
	return func(c *config) { c.baseDirFunc = fn }
}

// WithExtraReadDirs adds additional directories permitted for read-only inspection
// (for example ~/.clapbot/state/spills) without permitting writes outside baseDir.
func WithExtraReadDirs(dirs ...string) Option {
	return func(c *config) {
		for _, d := range dirs {
			if strings.TrimSpace(d) != "" {
				c.extraReadDirs = append(c.extraReadDirs, d)
			}
		}
	}
}

// WithMaxFileSize sets maximum file read size (default 512KB).
func WithMaxFileSize(n int64) Option {
	return func(c *config) { c.maxFileSize = n }
}

// WithTimeout sets custom execution timeout (e.g. for Shell).
func WithTimeout(d time.Duration) Option {
	return func(c *config) { c.timeout = d }
}

// WithWorkDir sets working directory for command execution.
func WithWorkDir(dir string) Option {
	return func(c *config) { c.workDir = dir }
}

// WithWorkDirFunc dynamically resolves the working directory per call from ctx.
// When fn returns an empty string, the static working directory from WithWorkDir is used.
func WithWorkDirFunc(fn func(context.Context) string) Option {
	return func(c *config) { c.workDirFunc = fn }
}

func (c config) resolveBaseDir(ctx context.Context) string {
	if c.baseDirFunc != nil {
		if dir := c.baseDirFunc(ctx); dir != "" {
			return dir
		}
	}
	return c.baseDir
}

func (c config) resolveWorkDir(ctx context.Context) string {
	if c.workDirFunc != nil {
		if dir := c.workDirFunc(ctx); dir != "" {
			return dir
		}
	}
	return c.workDir
}

func parseOpts(opts []Option) config {
	var cfg config
	for _, o := range opts {
		if o != nil {
			o(&cfg)
		}
	}
	return cfg
}

func resolvePath(baseDir, path string) (string, error) {
	clean := filepath.Clean(path)
	if baseDir == "" {
		return clean, nil
	}
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", err
	}
	realBase, err := filepath.EvalSymlinks(absBase)
	if err != nil {
		realBase = absBase
	}

	target := clean
	if !filepath.IsAbs(target) {
		target = filepath.Join(absBase, target)
	} else {
		target = filepath.Clean(target)
	}
	rel, err := filepath.Rel(absBase, target)
	if err != nil || strings.HasPrefix(rel, "..") || rel == ".." {
		return "", fmt.Errorf("access denied: path %q is outside allowed directory %q", path, baseDir)
	}

	// Verify symlinks do not escape baseDir
	realTarget := evalSymlinksAncestor(target)
	realRel, err := filepath.Rel(realBase, realTarget)
	if err != nil || strings.HasPrefix(realRel, "..") || realRel == ".." {
		return "", fmt.Errorf("access denied: path %q resolves outside allowed directory %q", path, baseDir)
	}

	return target, nil
}

// resolveReadPath resolves path against baseDir first, then against any configured
// extraReadDirs (for read-only inspection of allowed external paths such as spill files).
func resolveReadPath(baseDir string, extraReadDirs []string, path string) (string, error) {
	target, err := resolvePath(baseDir, path)
	if err == nil || baseDir == "" || len(extraReadDirs) == 0 {
		return target, err
	}
	if filepath.IsAbs(filepath.Clean(path)) {
		for _, dir := range extraReadDirs {
			if t, rerr := resolvePath(dir, path); rerr == nil {
				return t, nil
			}
		}
	}
	return "", err
}

func evalSymlinksAncestor(p string) string {
	if realPath, err := filepath.EvalSymlinks(p); err == nil {
		return realPath
	}
	dir := filepath.Dir(p)
	if dir == p || dir == "." || dir == "/" {
		return p
	}
	realDir := evalSymlinksAncestor(dir)
	return filepath.Join(realDir, filepath.Base(p))
}

const (
	defaultReadFileLines = 500
	maxReadFileLines     = 2000
	defaultShellTimeout  = 60 * time.Second
	maxShellTimeout      = 600 * time.Second
	maxShellStreamBytes  = 2 * 1024 * 1024
)

type readFileInput struct {
	Path        string `json:"path" desc:"The path of the file to read"`
	Offset      int    `json:"offset,omitempty" desc:"Optional 1-based starting line number (default 1)"`
	Limit       int    `json:"limit,omitempty" desc:"Optional maximum number of lines to return (default 500, max 2000)"`
	LineNumbers *bool  `json:"line_numbers,omitempty" desc:"Prefix each output line with its 1-based line number (default true)"`
}

// ReadFile returns a tool to inspect file contents with optional line slicing and numbering. Marked ReadOnly.
func ReadFile(opts ...Option) react.Tool {
	cfg := parseOpts(opts)
	maxSize := cfg.maxFileSize
	if maxSize <= 0 {
		maxSize = 512 * 1024
	}

	return react.NewTool(
		"read_file",
		"Read file contents at the given path, optionally sliced by 1-based line offset and limit.",
		func(ctx context.Context, in readFileInput) (string, error) {
			target, err := resolveReadPath(cfg.resolveBaseDir(ctx), cfg.extraReadDirs, in.Path)
			if err != nil {
				return "", err
			}
			info, err := os.Stat(target)
			if err != nil {
				return "", err
			}
			if info.IsDir() {
				return "", fmt.Errorf("%s is a directory", in.Path)
			}
			f, err := os.Open(target)
			if err != nil {
				return "", err
			}
			defer func() { _ = f.Close() }()

			data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
			if err != nil {
				return "", err
			}
			probeLen := min(len(data), 512)
			if bytes.IndexByte(data[:probeLen], 0) >= 0 {
				return "", fmt.Errorf("%s appears to be a binary file (%d bytes)", in.Path, info.Size())
			}

			byteTruncated := false
			if int64(len(data)) > maxSize {
				data = utf8util.TruncateBytes(data, int(maxSize))
				byteTruncated = true
			}

			showLineNumbers := true
			if in.LineNumbers != nil {
				showLineNumbers = *in.LineNumbers
			}

			raw := string(data)
			if raw == "" {
				return "", nil
			}
			lines := strings.Split(raw, "\n")
			// Avoid counting a trailing newline as an extra empty line.
			hasTrailingNL := strings.HasSuffix(raw, "\n")
			if hasTrailingNL && len(lines) > 0 && lines[len(lines)-1] == "" {
				lines = lines[:len(lines)-1]
			}
			totalLines := len(lines)

			offset := in.Offset
			if offset <= 0 {
				offset = 1
			}
			if offset > totalLines {
				return fmt.Sprintf("[offset %d is beyond end of file (%d lines)]", offset, totalLines), nil
			}

			limit := in.Limit
			if limit <= 0 {
				limit = defaultReadFileLines
			}
			if limit > maxReadFileLines {
				limit = maxReadFileLines
			}

			startIdx := offset - 1
			endIdx := min(totalLines, startIdx+limit)
			slice := lines[startIdx:endIdx]

			var b strings.Builder
			for i, line := range slice {
				if i > 0 {
					b.WriteByte('\n')
				}
				if showLineNumbers {
					fmt.Fprintf(&b, "%d\t%s", offset+i, line)
				} else {
					b.WriteString(line)
				}
			}

			if endIdx < totalLines {
				fmt.Fprintf(&b, "\n\n[showing lines %d-%d of %d total; pass offset=%d to continue]", offset, endIdx, totalLines, endIdx+1)
			} else if byteTruncated {
				b.WriteString("\n...[truncated]")
			}
			return b.String(), nil
		},
		react.ReadOnly(),
	)
}

type writeFileInput struct {
	Path    string `json:"path" desc:"The path of the file to write"`
	Content string `json:"content" desc:"The content to write into the file"`
}

// WriteFile returns a tool to create or overwrite files. Marked Destructive.
func WriteFile(opts ...Option) react.Tool {
	cfg := parseOpts(opts)
	return react.NewTool(
		"write_file",
		"Write text content to a file. Overwrites existing files and creates parent directories if needed.",
		func(ctx context.Context, in writeFileInput) (string, error) {
			target, err := resolvePath(cfg.resolveBaseDir(ctx), in.Path)
			if err != nil {
				return "", err
			}
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return "", err
			}
			if err := os.WriteFile(target, []byte(in.Content), 0644); err != nil {
				return "", err
			}
			return fmt.Sprintf("Successfully wrote %d bytes to %s", len(in.Content), target), nil
		},
		react.Destructive(),
	)
}

type editFileInput struct {
	Path       string `json:"path" desc:"The path of the file to edit"`
	OldString  string `json:"old_string" desc:"The exact text chunk to replace"`
	NewString  string `json:"new_string" desc:"The replacement text"`
	ReplaceAll bool   `json:"replace_all,omitempty" desc:"When true, replace all occurrences of old_string instead of requiring a single unique match"`
}

// EditFile returns a tool to safely replace unique (or all) chunks of text in a file. Marked Destructive.
func EditFile(opts ...Option) react.Tool {
	cfg := parseOpts(opts)
	return react.NewTool(
		"edit_file",
		"Perform a surgical search-and-replace of an exact text chunk in a file. old_string must appear exactly once unless replace_all is true.",
		func(ctx context.Context, in editFileInput) (string, error) {
			target, err := resolvePath(cfg.resolveBaseDir(ctx), in.Path)
			if err != nil {
				return "", err
			}
			if in.OldString == "" {
				return "", fmt.Errorf("old_string cannot be empty")
			}

			info, err := os.Stat(target)
			if err != nil {
				return "", err
			}
			perm := info.Mode().Perm()

			contentBytes, err := os.ReadFile(target)
			if err != nil {
				return "", err
			}
			content := string(contentBytes)

			count := strings.Count(content, in.OldString)
			if count == 0 {
				slog.ErrorContext(ctx, "edit_file: old_string not found", "path", target)
				return "", fmt.Errorf("old_string not found in %s", target)
			}
			if !in.ReplaceAll && count > 1 {
				slog.ErrorContext(ctx, "edit_file: old_string matches multiple occurrences", "count", count, "path", target)
				return "", fmt.Errorf("old_string matches %d occurrences in %s; must be uniquely identifiable (or pass replace_all=true)", count, target)
			}

			var updated string
			var summary string
			if in.ReplaceAll {
				updated = strings.ReplaceAll(content, in.OldString, in.NewString)
				summary = fmt.Sprintf("Successfully edited %s (%d replacements)", target, count)
			} else {
				idx := strings.Index(content, in.OldString)
				startLine := strings.Count(content[:idx], "\n") + 1
				endLine := startLine + strings.Count(in.NewString, "\n")
				updated = strings.Replace(content, in.OldString, in.NewString, 1)
				if endLine == startLine {
					summary = fmt.Sprintf("Successfully edited %s (line %d, 1 replacement)", target, startLine)
				} else {
					summary = fmt.Sprintf("Successfully edited %s (lines %d-%d, 1 replacement)", target, startLine, endLine)
				}
			}

			if err := os.WriteFile(target, []byte(updated), perm); err != nil {
				return "", fmt.Errorf("failed to write updated file: %w", err)
			}
			return summary, nil
		},
		react.Destructive(),
	)
}

type listDirInput struct {
	Path string `json:"path" desc:"The directory path to list"`
}

// ListDir returns a tool to list directory entries. Marked ReadOnly.
func ListDir(opts ...Option) react.Tool {
	cfg := parseOpts(opts)
	return react.NewTool(
		"list_dir",
		"List files and subdirectories in a directory path.",
		func(ctx context.Context, in listDirInput) (string, error) {
			p := in.Path
			if p == "" {
				p = "."
			}
			target, err := resolvePath(cfg.resolveBaseDir(ctx), p)
			if err != nil {
				return "", err
			}
			entries, err := os.ReadDir(target)
			if err != nil {
				return "", err
			}
			var lines []string
			for _, e := range entries {
				kind := "file"
				if e.IsDir() {
					kind = "dir"
				}
				lines = append(lines, fmt.Sprintf("%-5s %s", kind, e.Name()))
			}
			if len(lines) == 0 {
				return "(empty directory)", nil
			}
			return strings.Join(lines, "\n"), nil
		},
		react.ReadOnly(),
	)
}

type shellInput struct {
	Command        string `json:"command" desc:"The shell command to execute"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty" desc:"Optional timeout in seconds (default 60, max 600)"`
}

type cappedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.limit <= 0 {
		return c.buf.Write(p)
	}
	rem := c.limit - c.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			_, _ = c.buf.Write(p)
		} else {
			_, _ = c.buf.Write(p[:rem])
			c.truncated = true
		}
	} else if len(p) > 0 {
		c.truncated = true
	}
	// Always report full write so child processes never die with EPIPE due to cap.
	return len(p), nil
}

func (c *cappedBuffer) String() string {
	if !c.truncated {
		return c.buf.String()
	}
	b := utf8util.TruncateBytes(c.buf.Bytes(), c.buf.Len())
	return string(b) + "\n...[stream output capped at 2MB]"
}

// Shell returns a tool to execute arbitrary bash/sh commands. Marked Destructive and Sequential.
func Shell(opts ...Option) react.Tool {
	cfg := parseOpts(opts)
	baseTimeout := cfg.timeout
	if baseTimeout <= 0 {
		baseTimeout = defaultShellTimeout
	}

	return react.NewTool(
		"shell",
		"Execute a command in the system shell. Returns stdout and stderr.",
		func(ctx context.Context, in shellInput) (string, error) {
			if strings.TrimSpace(in.Command) == "" {
				return "", fmt.Errorf("command cannot be empty")
			}
			shell := "bash"
			if _, err := exec.LookPath("bash"); err != nil {
				shell = "sh"
			}

			timeout := baseTimeout
			if in.TimeoutSeconds > 0 {
				timeout = time.Duration(in.TimeoutSeconds) * time.Second
				if timeout > maxShellTimeout {
					timeout = maxShellTimeout
				}
			}

			cctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()

			cmd := exec.CommandContext(cctx, shell, "-c", in.Command)
			prepareShellCmd(cmd)
			if workDir := cfg.resolveWorkDir(ctx); workDir != "" {
				cmd.Dir = workDir
			}
			outBuf := &cappedBuffer{limit: maxShellStreamBytes}
			errBuf := &cappedBuffer{limit: maxShellStreamBytes}
			cmd.Stdout = outBuf
			cmd.Stderr = errBuf

			runErr := cmd.Run()
			out := outBuf.String()
			errStr := errBuf.String()

			var res strings.Builder
			if out != "" {
				res.WriteString(out)
			}
			if errStr != "" {
				if res.Len() > 0 {
					res.WriteString("\n[stderr]:\n")
				}
				res.WriteString(errStr)
			}

			if runErr != nil {
				slog.ErrorContext(ctx, "shell command failed", "command", in.Command, "error", runErr)
				if cctx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
					if res.Len() > 0 {
						return res.String(), fmt.Errorf("command timed out after %s: %w", timeout, runErr)
					}
					return fmt.Sprintf("command timed out after %s", timeout), fmt.Errorf("command timed out after %s: %w", timeout, runErr)
				}
				if res.Len() > 0 {
					return res.String(), fmt.Errorf("exit status: %w", runErr)
				}
				return fmt.Sprintf("failed to execute: %v", runErr), runErr
			}
			if res.Len() == 0 {
				return "(command executed with no output)", nil
			}
			return res.String(), nil
		},
		react.Destructive(),
		react.Sequential(),
	)
}

// NewFilesystem returns standard file and search tools confined to baseDir.
// Additional options (such as WithBaseDirFunc or WithExtraReadDirs) are applied to every returned tool.
func NewFilesystem(baseDir string, opts ...Option) []react.Tool {
	allOpts := make([]Option, 0, len(opts)+1)
	allOpts = append(allOpts, WithBaseDir(baseDir))
	allOpts = append(allOpts, opts...)
	return []react.Tool{
		ReadFile(allOpts...),
		WriteFile(allOpts...),
		EditFile(allOpts...),
		ListDir(allOpts...),
		Glob(allOpts...),
		Grep(allOpts...),
	}
}
