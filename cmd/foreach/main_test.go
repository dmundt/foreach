package main

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestIsHidden(t *testing.T) {
	if !isHidden(".git") {
		t.Fatalf(".git should be considered hidden")
	}
	if isHidden(".") {
		t.Fatalf(". should not be considered hidden by this check")
	}
	if isHidden("..") {
		t.Fatalf(".. should not be considered hidden by this check")
	}
	if isHidden("normal") {
		t.Fatalf("normal should not be hidden")
	}
}

func TestWalkDepth_Level1(t *testing.T) {
	root := t.TempDir()
	mustMkdirAll(t, filepath.Join(root, "a"))
	mustMkdirAll(t, filepath.Join(root, "b"))
	mustMkdirAll(t, filepath.Join(root, "a", "x"))

	var visited []string
	err := walkDepth(root, 1, false, func(dir string) error {
		visited = append(visited, filepath.Base(dir))
		return nil
	})
	if err != nil {
		t.Fatalf("walkDepth error: %v", err)
	}

	// Should only include immediate subfolders a and b
	if !containsAll(visited, []string{"a", "b"}) || contains(visited, "x") {
		t.Fatalf("unexpected visited for level=1: %v", visited)
	}
}

func TestWalkDepth_Level2_IncludesNested(t *testing.T) {
	root := t.TempDir()
	mustMkdirAll(t, filepath.Join(root, "a", "x"))
	mustMkdirAll(t, filepath.Join(root, "b"))

	var visited []string
	err := walkDepth(root, 2, false, func(dir string) error {
		visited = append(visited, strings.TrimPrefix(dir, root+string(os.PathSeparator)))
		return nil
	})
	if err != nil {
		t.Fatalf("walkDepth error: %v", err)
	}
	if !containsAll(visited, []string{"a", filepath.Join("a", "x"), "b"}) {
		t.Fatalf("expected nested paths, got %v", visited)
	}
}

func TestWalkDepth_SkipHidden(t *testing.T) {
	root := t.TempDir()
	mustMkdirAll(t, filepath.Join(root, ".hidden"))
	mustMkdirAll(t, filepath.Join(root, "visible"))

	var visited []string
	err := walkDepth(root, 1, true, func(dir string) error {
		visited = append(visited, filepath.Base(dir))
		return nil
	})
	if err != nil {
		t.Fatalf("walkDepth error: %v", err)
	}
	if contains(visited, ".hidden") || !contains(visited, "visible") {
		t.Fatalf("hidden filtering failed: %v", visited)
	}
}

func TestRun_DryRunFiltersBySubdir(t *testing.T) {
	root := t.TempDir()
	has := filepath.Join(root, "a")
	hasGit := filepath.Join(has, ".git")
	no := filepath.Join(root, "b")
	mustMkdirAll(t, hasGit)
	mustMkdirAll(t, no)

	// Capture stdout to confirm only the matching directory is printed
	out := captureStdout(t, func() {
		cfg := RunnerConfig{
			root:       root,
			subdir:     ".git",
			depth:      1,
			cmd:        "cmd",
			cmdArgs:    []string{"/c", "echo", "OK"},
			parallel:   1,
			skipHidden: true,
			verbose:    true,
			dryRun:     true,
		}
		if runtime.GOOS != "windows" {
			cfg.cmd = "sh"
			cfg.cmdArgs = []string{"-c", "echo OK"}
		}
		if err := run(cfg); err != nil {
			t.Fatalf("run returned error: %v", err)
		}
	})

	cwd, _ := os.Getwd()
	wantHas := formatDisplayPath(cwd, has, "relative")
	wantNo := formatDisplayPath(cwd, no, "relative")
	if !strings.Contains(out, wantHas) {
		t.Fatalf("expected output to contain matching dir %q, got: %s", wantHas, out)
	}
	if strings.Contains(out, wantNo) {
		t.Fatalf("did not expect output to contain non-matching dir %q, got: %s", wantNo, out)
	}
}

func TestRunCommandInDir_Succeeds(t *testing.T) {
	dir := t.TempDir()
	var cmd string
	var args []string
	if runtime.GOOS == "windows" {
		cmd = "cmd"
		args = []string{"/c", "echo", "OK"}
	} else {
		cmd = "sh"
		args = []string{"-c", "echo OK"}
	}
	if err := runCommandInDir(cmd, args, dir, buildPrefix(dir, dir, dir, "relative", "[{{.Base}}] "), nil); err != nil {
		t.Fatalf("runCommandInDir returned error: %v", err)
	}
}

// Helpers
func mustMkdirAll(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
}

func containsAll(haystack []string, needles []string) bool {
	for _, n := range needles {
		if !contains(haystack, n) {
			return false
		}
	}
	return true
}

func contains(haystack []string, needle string) bool {
	return slices.Contains(haystack, needle)
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = w
	fn()
	_ = w.Close()
	os.Stdout = old
	b, _ := io.ReadAll(r)
	_ = r.Close()
	return string(b)
}

func TestBuildPrefix_DefaultAndTemplate(t *testing.T) {
	cwd := t.TempDir()
	dir := filepath.Join(cwd, "proj")
	mustMkdirAll(t, dir)
	def := buildPrefix(cwd, cwd, dir, "relative", "")
	if !strings.HasPrefix(def, "[") || !strings.HasSuffix(def, "] ") {
		t.Fatalf("default prefix format unexpected: %q", def)
	}
	cust := buildPrefix(cwd, cwd, dir, "relative", "[{{.Base} ")
	// The template is invalid (missing closing braces), so it should fall back to default format.
	if cust != def {
		t.Fatalf("invalid template should fall back to default, got %q want %q", cust, def)
	}
	cust2 := buildPrefix(cwd, cwd, dir, "relative", "[{{.Base}}] ")
	if cust2 != "[proj] " {
		t.Fatalf("template prefix unexpected: %q", cust2)
	}
}
