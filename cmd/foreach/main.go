package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"text/template"
)

// RunnerConfig holds configuration for the iteration
type RunnerConfig struct {
	root           string
	subdir         string
	depth          int
	cmd            string
	cmdArgs        []string
	parallel       int
	skipHidden     bool
	verbose        bool
	dryRun         bool
	prefixMode     string // "relative" (default) or "full"
	prefixTemplate string // optional Go text/template for custom prefix
	separator      string // line printed between executed commands
}

func main() {
	cfg := parseFlags()

	if err := run(cfg); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func parseFlags() RunnerConfig {
	var (
		depth          int
		subdir         string
		root           string
		parallel       int
		skipHidden     bool
		verbose        bool
		dryRun         bool
		prefixMode     string
		prefixTemplate string
		separator      string
	)

	// Long flags
	flag.IntVar(&depth, "level", 1, "Recursion depth (1 = only immediate subfolders)")
	flag.StringVar(&subdir, "subdir", "", "Subfolder to check for presence")
	flag.StringVar(&root, "root", ".", "Root folder to start iteration from")
	flag.IntVar(&parallel, "parallel", runtime.NumCPU(), "Run up to N commands in parallel (>=1)")
	flag.BoolVar(&skipHidden, "skip-hidden", true, "Skip folders whose names start with '.'")
	flag.BoolVar(&verbose, "v", false, "Verbose output")
	flag.BoolVar(&dryRun, "dry-run", false, "List matching directories but do not execute the command")
	flag.StringVar(&prefixMode, "prefix", "relative", "Prefix path mode for output: relative|full (default: relative)")
	flag.StringVar(&prefixTemplate, "prefix-template", "[{{.Base}}] ", "Custom Go template for output prefix. Vars: {{.Display}} {{.Dir}} {{.Rel}} {{.Root}} {{.CWD}} {{.Base}}. Example: '[{{.Base}}] '")
	flag.StringVar(&separator, "sep", "", "Separator line to print between executed commands (empty to disable)")

	// Short aliases (inherit current values to avoid overriding defaults)
	flag.IntVar(&depth, "l", depth, "Alias of --level")
	flag.StringVar(&subdir, "s", subdir, "Alias of --subdir")
	flag.StringVar(&root, "r", root, "Alias of --root")
	flag.IntVar(&parallel, "p", parallel, "Alias of --parallel")
	flag.BoolVar(&dryRun, "n", dryRun, "Alias of --dry-run")
	flag.StringVar(&separator, "e", separator, "Alias of --sep")

	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "Usage:\n  %s [flags] <command> [args...]\n  %s [flags] -- <command> [args...]\n", os.Args[0], os.Args[0])
		fmt.Fprintln(flag.CommandLine.Output(), "\nIterate directories and run a command if a specific subfolder exists.")
		fmt.Fprintln(flag.CommandLine.Output(), "\nFlags:")
		flag.PrintDefaults()
	}

	flag.Parse()

	// Determine command to execute from remaining args
	rest := flag.Args()
	var command string
	var args []string
	if len(rest) == 0 {
		fmt.Fprintln(os.Stderr, "no command provided; specify after flags or after --")
		flag.Usage()
		os.Exit(2)
	}
	if rest[0] == "--" {
		if len(rest) < 2 {
			fmt.Fprintln(os.Stderr, "missing command after --")
			flag.Usage()
			os.Exit(2)
		}
		command = rest[1]
		args = rest[2:]
	} else {
		command = rest[0]
		args = rest[1:]
	}

	if depth < 1 {
		depth = 1
	}
	if parallel < 1 {
		parallel = 1
	}

	r := root
	if r == "" {
		r = "."
	}

	return RunnerConfig{
		root:           r,
		subdir:         subdir,
		depth:          depth,
		cmd:            command,
		cmdArgs:        args,
		parallel:       parallel,
		skipHidden:     skipHidden,
		verbose:        verbose,
		dryRun:         dryRun,
		prefixMode:     strings.ToLower(prefixMode),
		prefixTemplate: prefixTemplate,
		separator:      separator,
	}
}

func run(cfg RunnerConfig) error {
	absRoot, err := filepath.Abs(cfg.root)
	if err != nil {
		return err
	}

	// Determine base for relative prefix formatting
	cwd, cwdErr := os.Getwd()
	if cwdErr != nil {
		cwd = absRoot
	}

	// Channel pipeline
	tasks := make(chan string)
	errs := make(chan error, 1)
	done := make(chan struct{})

	// Producer: walk directories up to depth
	go func() {
		defer close(tasks)
		defer close(errs)
		err := walkDepth(absRoot, cfg.depth, cfg.skipHidden, func(dir string) error {
			// Only enqueue if subdir exists
			p := filepath.Join(dir, cfg.subdir)
			if info, err := os.Stat(p); err == nil && info.IsDir() {
				if cfg.verbose {
					fmt.Println("match:", formatDisplayPath(cwd, dir, cfg.prefixMode))
				}
				tasks <- dir
			}
			return nil
		})
		if err != nil {
			errs <- err
		}
	}()

	// Consumers: run commands with worker pool
	var wg sync.WaitGroup
	errCh := make(chan error, cfg.parallel)
	var execCount int64
	// Global separator coordinator used to print separator between blocks across workers
	coord := &sepCoordinator{sep: cfg.separator}
	for i := 0; i < cfg.parallel; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for dir := range tasks {
				if cfg.dryRun {
					if cfg.verbose {
						fmt.Println("dry-run:", formatDisplayPath(cwd, dir, cfg.prefixMode))
					}
					continue
				}
				// Count this execution
				atomic.AddInt64(&execCount, 1)
				pref := buildPrefix(cwd, absRoot, dir, cfg.prefixMode, cfg.prefixTemplate)
				if err := runCommandInDir(cfg.cmd, cfg.cmdArgs, dir, pref, coord); err != nil {
					errCh <- fmt.Errorf("%s: %w", dir, err)
				}
			}
		}()
	}

	// Close errCh when workers finish
	go func() {
		wg.Wait()
		close(done)
		close(errCh)
	}()

	// Collect errors
	var allErrs []string
	for {
		select {
		case e := <-errs:
			if e != nil {
				allErrs = append(allErrs, e.Error())
			}
			errs = nil // avoid blocking if producer exits later
		case e, ok := <-errCh:
			if !ok {
				errCh = nil
			} else if e != nil {
				allErrs = append(allErrs, e.Error())
			}
		case <-done:
			done = nil
		}
		if errs == nil && errCh == nil && done == nil {
			break
		}
	}

	// Print total executed commands
	fmt.Fprintf(os.Stdout, "Commands executed: %d\n", execCount)

	if len(allErrs) > 0 {
		return errors.New(strings.Join(allErrs, "\n"))
	}
	return nil
}

func walkDepth(root string, depth int, skipHidden bool, visit func(dir string) error) error {
	// BFS by levels
	type item struct {
		path string
		lvl  int
	}
	queue := []item{{root, 1}}
	for len(queue) > 0 {
		it := queue[0]
		queue = queue[1:]

		// Enumerate immediate subdirectories
		entries, err := os.ReadDir(it.path)
		if err != nil {
			return fmt.Errorf("read %s: %w", it.path, err)
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			name := e.Name()
			if skipHidden && isHidden(name) {
				continue
			}
			dirPath := filepath.Join(it.path, name)

			// Visit each directory except the root level itself
			if err := visit(dirPath); err != nil {
				return err
			}
			if it.lvl < depth {
				queue = append(queue, item{dirPath, it.lvl + 1})
			}
		}
	}
	return nil
}

func isHidden(name string) bool {
	// Common dot-prefix check
	if strings.HasPrefix(name, ".") && name != "." && name != ".." {
		return true
	}
	return false
}

func runCommandInDir(command string, args []string, dir string, prefix string, coord *sepCoordinator) error {
	cmd := exec.Command(command, args...)
	cmd.Dir = dir
	cmd.Stdin = os.Stdin
	// Prefix output with directory for readability
	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()

	if err := cmd.Start(); err != nil {
		return err
	}

	// On first line emitted for this block, the coordinator may print a separator
	var once sync.Once
	announce := func() string {
		var s string
		once.Do(func() { s = coord.Next() })
		return s
	}
	// Stream outputs with a pre-first-line hook
	go pipeWithPrefix(prefix, stdout, os.Stdout, announce)
	go pipeWithPrefix(prefix, stderr, os.Stderr, announce)

	return cmd.Wait()
}

func pipeWithPrefix(prefix string, r io.Reader, w io.Writer, onFirst func() string) {
	scanner := bufio.NewScanner(r)
	firstPrinted := false
	for scanner.Scan() {
		if !firstPrinted && onFirst != nil {
			if s := onFirst(); s != "" {
				fmt.Fprintln(w, s)
			}
			firstPrinted = true
		}
		fmt.Fprintln(w, prefix+scanner.Text())
	}
}

// formatDisplayPath returns a string for output prefix depending on mode.
// mode: "relative" (default) -> ".<sep>relpath" or "." if same dir; "full" -> full path.
func formatDisplayPath(cwd, dir, mode string) string {
	if mode == "full" {
		return dir
	}
	rel, err := filepath.Rel(cwd, dir)
	if err != nil {
		return dir
	}
	if rel == "." {
		return "."
	}
	sep := string(os.PathSeparator)
	return "." + sep + rel
}

// buildPrefix renders the final prefix string based on mode/template.
// If templateStr is empty, defaults to "[<Display>] ".
func buildPrefix(cwd, root, dir, mode, templateStr string) string {
	display := formatDisplayPath(cwd, dir, mode)
	if strings.TrimSpace(templateStr) == "" {
		return fmt.Sprintf("[%s] ", display)
	}
	rel, _ := filepath.Rel(cwd, dir)
	data := struct {
		Display string
		Dir     string
		Rel     string
		Root    string
		CWD     string
		Base    string
	}{
		Display: display,
		Dir:     dir,
		Rel:     rel,
		Root:    root,
		CWD:     cwd,
		Base:    filepath.Base(dir),
	}
	tpl, err := template.New("prefix").Option("missingkey=zero").Parse(templateStr)
	if err != nil {
		return fmt.Sprintf("[%s] ", display)
	}
	var buf bytes.Buffer
	if err := tpl.Execute(&buf, data); err != nil {
		return fmt.Sprintf("[%s] ", display)
	}
	return buf.String()
}

// sepCoordinator serializes separator printing across workers.
type sepCoordinator struct {
	mu      sync.Mutex
	started bool
	sep     string
}

// Next returns the separator to print before the first line of a block, or "".
// For the very first block overall, returns "". For subsequent blocks, returns sep.
func (c *sepCoordinator) Next() string {
	if c == nil || c.sep == "" {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.started {
		c.started = true
		return ""
	}
	return c.sep
}
