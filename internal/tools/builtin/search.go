package builtin

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/gosolu/react"
)

var defaultIgnoredDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
}

const (
	defaultGlobMaxResults = 200
	hardGlobMaxResults    = 1000
	defaultGrepMaxResults = 100
	hardGrepMaxResults    = 500
	maxGrepFileBytes      = 2 * 1024 * 1024
)

type globInput struct {
	Pattern    string `json:"pattern" desc:"Glob pattern to match files (supports *, ?, and ** for recursive matching, e.g. '**/*.go')"`
	Path       string `json:"path,omitempty" desc:"Optional subdirectory relative to workspace to search within"`
	MaxResults int    `json:"max_results,omitempty" desc:"Optional maximum number of matching paths to return (default 200, max 1000)"`
}

// Glob returns a ReadOnly tool for fast pure-Go file pattern discovery within the workspace.
func Glob(opts ...Option) react.Tool {
	cfg := parseOpts(opts)
	return react.NewTool(
		"glob",
		"Find files matching a glob pattern (supports ** recursive wildcards) inside the workspace.",
		func(ctx context.Context, in globInput) (string, error) {
			pat := strings.TrimSpace(in.Pattern)
			if pat == "" {
				return "", fmt.Errorf("pattern cannot be empty")
			}

			baseDir := cfg.resolveBaseDir(ctx)
			root := in.Path
			if strings.TrimSpace(root) == "" {
				if baseDir != "" {
					root = "."
				} else {
					root = "."
				}
			}
			searchRoot, err := resolvePath(baseDir, root)
			if err != nil {
				return "", err
			}
			info, err := os.Stat(searchRoot)
			if err != nil {
				return "", err
			}
			if !info.IsDir() {
				return "", fmt.Errorf("%s is not a directory", root)
			}

			re, err := compileGlobRegexp(filepath.ToSlash(pat))
			if err != nil {
				return "", fmt.Errorf("invalid glob pattern %q: %w", pat, err)
			}

			maxRes := in.MaxResults
			if maxRes <= 0 {
				maxRes = defaultGlobMaxResults
			}
			if maxRes > hardGlobMaxResults {
				maxRes = hardGlobMaxResults
			}

			includeHiddenDotGit := strings.Contains(pat, ".git")
			includeNodeModules := strings.Contains(pat, "node_modules")

			var matches []string
			truncated := false
			walkErr := filepath.WalkDir(searchRoot, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if p == searchRoot {
					return nil
				}
				name := d.Name()
				if d.IsDir() {
					if name == ".git" && !includeHiddenDotGit {
						return filepath.SkipDir
					}
					if name == "node_modules" && !includeNodeModules {
						return filepath.SkipDir
					}
					return nil
				}
				if d.Type()&os.ModeSymlink != 0 {
					if _, rerr := resolvePath(baseDir, p); rerr != nil {
						return nil
					}
				}
				rel, err := filepath.Rel(searchRoot, p)
				if err != nil {
					return nil
				}
				slashRel := filepath.ToSlash(rel)
				if re.MatchString(slashRel) {
					if len(matches) >= maxRes {
						truncated = true
						return fs.SkipAll
					}
					matches = append(matches, slashRel)
				}
				return nil
			})
			if walkErr != nil && walkErr != fs.SkipAll {
				return "", walkErr
			}

			if len(matches) == 0 {
				return "(no files matched)", nil
			}
			sort.Strings(matches)
			var b strings.Builder
			b.WriteString(strings.Join(matches, "\n"))
			if truncated {
				fmt.Fprintf(&b, "\n\n[truncated at %d matches; narrow your pattern or path]", maxRes)
			}
			return b.String(), nil
		},
		react.ReadOnly(),
	)
}

type grepInput struct {
	Pattern         string `json:"pattern" desc:"Regular expression (RE2) or literal string to search for"`
	Path            string `json:"path,omitempty" desc:"Optional file or directory path within the workspace to search (default '.')"`
	Glob            string `json:"glob,omitempty" desc:"Optional file name/path glob filter (e.g. '*.go' or '**/*.md')"`
	Literal         bool   `json:"literal,omitempty" desc:"Treat pattern as a literal substring instead of a regular expression"`
	CaseInsensitive bool   `json:"case_insensitive,omitempty" desc:"Perform case-insensitive matching"`
	ContextLines    int    `json:"context_lines,omitempty" desc:"Number of lines of context before and after each match (0-5, content mode only)"`
	OutputMode      string `json:"output_mode,omitempty" desc:"Output format: 'content' (default), 'files_with_matches', or 'count'"`
	MaxResults      int    `json:"max_results,omitempty" desc:"Maximum number of matches or files to return (default 100, max 500)"`
}

// Grep returns a ReadOnly tool for fast pure-Go regex/literal content search across workspace files.
func Grep(opts ...Option) react.Tool {
	cfg := parseOpts(opts)
	return react.NewTool(
		"grep",
		"Search file contents in the workspace using a regular expression or literal string.",
		func(ctx context.Context, in grepInput) (string, error) {
			if in.Pattern == "" {
				return "", fmt.Errorf("pattern cannot be empty")
			}

			expr := in.Pattern
			if in.Literal {
				expr = regexp.QuoteMeta(expr)
			}
			if in.CaseInsensitive {
				expr = "(?i)" + expr
			}
			re, err := regexp.Compile(expr)
			if err != nil {
				return "", fmt.Errorf("invalid regex pattern %q: %w", in.Pattern, err)
			}

			var fileFilter *regexp.Regexp
			if g := strings.TrimSpace(in.Glob); g != "" {
				// If the filter has no path separator, match against base filename or any subpath.
				norm := filepath.ToSlash(g)
				if !strings.Contains(norm, "/") {
					norm = "**/" + norm
				}
				fileFilter, err = compileGlobRegexp(norm)
				if err != nil {
					return "", fmt.Errorf("invalid glob filter %q: %w", g, err)
				}
			}

			mode := strings.ToLower(strings.TrimSpace(in.OutputMode))
			if mode == "" {
				mode = "content"
			}
			switch mode {
			case "content", "files_with_matches", "count":
			default:
				return "", fmt.Errorf("invalid output_mode %q (must be content, files_with_matches, or count)", in.OutputMode)
			}

			ctxLines := in.ContextLines
			if ctxLines < 0 {
				ctxLines = 0
			}
			if ctxLines > 5 {
				ctxLines = 5
			}

			maxRes := in.MaxResults
			if maxRes <= 0 {
				maxRes = defaultGrepMaxResults
			}
			if maxRes > hardGrepMaxResults {
				maxRes = hardGrepMaxResults
			}

			baseDir := cfg.resolveBaseDir(ctx)
			targetArg := strings.TrimSpace(in.Path)
			if targetArg == "" {
				targetArg = "."
			}
			target, err := resolveReadPath(baseDir, cfg.extraReadDirs, targetArg)
			if err != nil {
				return "", err
			}
			info, err := os.Stat(target)
			if err != nil {
				return "", err
			}

			var results []string
			truncated := false

			searchOneFile := func(filePath, displayPath string) error {
				fi, statErr := os.Stat(filePath)
				if statErr != nil || fi.IsDir() || fi.Size() > maxGrepFileBytes {
					return nil
				}
				f, openErr := os.Open(filePath)
				if openErr != nil {
					return nil
				}
				defer func() { _ = f.Close() }()

				// Binary probe on first 512 bytes.
				var probe [512]byte
				n, readErr := f.Read(probe[:])
				if readErr != nil && readErr != io.EOF {
					return nil
				}
				if bytes.IndexByte(probe[:n], 0) >= 0 {
					return nil
				}
				if _, seekErr := f.Seek(0, io.SeekStart); seekErr != nil {
					return nil
				}

				scanner := bufio.NewScanner(f)
				scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

				if mode == "files_with_matches" {
					for scanner.Scan() {
						if re.MatchString(scanner.Text()) {
							if len(results) >= maxRes {
								truncated = true
								return fs.SkipAll
							}
							results = append(results, displayPath)
							return nil
						}
					}
					return nil
				}

				if mode == "count" {
					count := 0
					for scanner.Scan() {
						if re.MatchString(scanner.Text()) {
							count++
						}
					}
					if count > 0 {
						if len(results) >= maxRes {
							truncated = true
							return fs.SkipAll
						}
						results = append(results, fmt.Sprintf("%s:%d", displayPath, count))
					}
					return nil
				}

				// content mode (with optional context lines)
				var allLines []string
				if ctxLines > 0 {
					for scanner.Scan() {
						allLines = append(allLines, scanner.Text())
					}
					emitted := make(map[int]bool)
					for idx, line := range allLines {
						if !re.MatchString(line) {
							continue
						}
						if len(results) >= maxRes {
							truncated = true
							return fs.SkipAll
						}
						lo := max(0, idx-ctxLines)
						hi := min(len(allLines)-1, idx+ctxLines)
						for j := lo; j <= hi; j++ {
							if emitted[j] {
								continue
							}
							emitted[j] = true
							sep := "-"
							if j == idx {
								sep = ":"
							}
							results = append(results, fmt.Sprintf("%s:%d%s%s", displayPath, j+1, sep, allLines[j]))
							if len(results) >= maxRes {
								truncated = true
								return fs.SkipAll
							}
						}
					}
					return nil
				}

				lineNo := 0
				for scanner.Scan() {
					lineNo++
					line := scanner.Text()
					if re.MatchString(line) {
						if len(results) >= maxRes {
							truncated = true
							return fs.SkipAll
						}
						results = append(results, fmt.Sprintf("%s:%d:%s", displayPath, lineNo, line))
					}
				}
				return nil
			}

			if !info.IsDir() {
				disp := filepath.ToSlash(targetArg)
				if err := searchOneFile(target, disp); err != nil && err != fs.SkipAll {
					return "", err
				}
			} else {
				walkErr := filepath.WalkDir(target, func(p string, d fs.DirEntry, err error) error {
					if err != nil {
						return nil
					}
					if ctx.Err() != nil {
						return ctx.Err()
					}
					if p == target {
						return nil
					}
					if d.IsDir() {
						if defaultIgnoredDirs[d.Name()] {
							return filepath.SkipDir
						}
						return nil
					}
					if d.Type()&os.ModeSymlink != 0 {
						if _, rerr := resolveReadPath(baseDir, cfg.extraReadDirs, p); rerr != nil {
							return nil
						}
					}
					rel, relErr := filepath.Rel(target, p)
					if relErr != nil {
						return nil
					}
					slashRel := filepath.ToSlash(rel)
					if fileFilter != nil && !fileFilter.MatchString(slashRel) && !fileFilter.MatchString(path.Base(slashRel)) {
						return nil
					}
					return searchOneFile(p, slashRel)
				})
				if walkErr != nil && walkErr != fs.SkipAll {
					return "", walkErr
				}
			}

			if len(results) == 0 {
				return "(no matches found)", nil
			}
			var b strings.Builder
			b.WriteString(strings.Join(results, "\n"))
			if truncated {
				fmt.Fprintf(&b, "\n\n[truncated at %d results; narrow your pattern, path, or glob]", maxRes)
			}
			return b.String(), nil
		},
		react.ReadOnly(),
	)
}

// compileGlobRegexp translates a slash-separated glob pattern (supporting *, ?, [...], and **)
// into an anchored RE2 regular expression.
func compileGlobRegexp(pattern string) (*regexp.Regexp, error) {
	pattern = strings.TrimPrefix(pattern, "./")
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(pattern); {
		switch pattern[i] {
		case '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				// Consume consecutive '*' runs.
				for i < len(pattern) && pattern[i] == '*' {
					i++
				}
				if i < len(pattern) && pattern[i] == '/' {
					i++
					b.WriteString("(?:.*/)?")
				} else {
					b.WriteString(".*")
				}
			} else {
				i++
				b.WriteString("[^/]*")
			}
		case '?':
			i++
			b.WriteString("[^/]")
		case '[':
			end := strings.IndexByte(pattern[i+1:], ']')
			if end < 0 {
				b.WriteString(`\[`)
				i++
				continue
			}
			cls := pattern[i+1 : i+1+end]
			if strings.HasPrefix(cls, "!") {
				cls = "^" + cls[1:]
			}
			b.WriteByte('[')
			b.WriteString(cls)
			b.WriteByte(']')
			i += end + 2
		default:
			b.WriteString(regexp.QuoteMeta(string(pattern[i])))
			i++
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}
