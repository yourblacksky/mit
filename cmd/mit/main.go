package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/hj/mit/internal/repo"
)

var version = "dev"

// command is a named subcommand of the mit CLI. run receives the arguments
// after the command name.
type command struct {
	name string
	run  func(ctx context.Context, args []string, stdout, stderr io.Writer) error
}

// commands lists the subcommands dispatched by run, in help order.
var commands = []command{
	{"init", runInit},
	{"clone", runClone},
	{"add", runAdd},
	{"status", runStatus},
	{"commit", runCommit},
	{"log", runLog},
	{"branch", runBranch},
	{"tag", runTag},
	{"diff", runDiff},
	{"reset", runReset},
	{"merge", runMerge},
	{"rebase", runRebase},
	{"stash", runStash},
	{"checkout", runCheckout},
	{"remote", runRemote},
	{"push", runPush},
	{"pull", runPull},
	{"serve", runServe},
	{"count-objects", runCountObjects},
	{"fsck", runFsck},
	{"gc", runGC},
	{"repack", runRepack},
}

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "mit: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printUsage(stdout)
		return nil
	}

	switch args[0] {
	case "help", "-h", "--help":
		printUsage(stdout)
		return nil
	case "version", "--version":
		fmt.Fprintf(stdout, "mit version %s\n", version)
		return nil
	}
	for _, cmd := range commands {
		if cmd.name == args[0] {
			return cmd.run(ctx, args[1:], stdout, stderr)
		}
	}
	return fmt.Errorf("unknown command %q; run 'mit help'", args[0])
}

func runClone(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("clone", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 || fs.NArg() > 2 {
		return errors.New("usage: mit clone <url> [<directory>]")
	}
	directory := ""
	if fs.NArg() == 2 {
		directory = fs.Arg(1)
	}
	r, result, err := repo.Clone(ctx, fs.Arg(0), directory)
	if err != nil {
		return err
	}
	defer r.Close()
	fmt.Fprintf(stdout, "Cloned %s at %s (%d objects, %s)\n",
		result.Branch, shortID(result.Commit), result.ObjectsTransferred,
		repo.FormatBytes(result.ObjectBytes))
	return nil
}

func runInit(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return err
	}
	dir := "."
	if fs.NArg() > 1 {
		return errors.New("usage: mit init [directory]")
	}
	if fs.NArg() == 1 {
		dir = fs.Arg(0)
	}
	r, err := repo.Init(dir)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Initialized empty mit repository in %s\n", r.MetaDir)
	return nil
}

func runAdd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("add", flag.ContinueOnError)
	fs.SetOutput(stderr)
	all := fs.Bool("A", false, "stage all changes")
	allLong := fs.Bool("all", false, "stage all changes")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pathspecs := fs.Args()
	if *all || *allLong {
		pathspecs = []string{"-A"}
	}
	r, err := repo.Open(".")
	if err != nil {
		return err
	}
	result, err := r.Add(ctx, pathspecs)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Staged %d files (%d new objects, %s stored)\n",
		result.Files, result.NewChunks, repo.FormatBytes(result.NewStoredBytes))
	return nil
}

func runCommit(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("commit", flag.ContinueOnError)
	fs.SetOutput(stderr)
	message := fs.String("m", "", "snapshot message")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: mit commit [-m message]")
	}
	r, err := repo.Open(".")
	if err != nil {
		return err
	}
	result, err := r.CommitIndex(*message)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "[%s] %s\n %d files, %s logical\n",
		shortID(result.Manifest.ID), result.Manifest.Message,
		len(result.Manifest.Files), repo.FormatBytes(result.Manifest.LogicalSize))
	return nil
}

func runStatus(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: mit status")
	}
	r, err := repo.Open(".")
	if err != nil {
		return err
	}
	status, err := r.WorktreeStatus(ctx)
	if err != nil {
		return err
	}
	printStatus(stdout, status)
	return nil
}

func runLog(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("log", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return errors.New("usage: mit log [<revision>]")
	}
	r, err := repo.Open(".")
	if err != nil {
		return err
	}
	revision := "HEAD"
	if fs.NArg() == 1 {
		revision = fs.Arg(0)
	}
	manifests, err := r.History(revision)
	if err != nil {
		return err
	}
	for _, m := range manifests {
		fmt.Fprintf(stdout, "commit %s\nDate:   %s\n\n    %s\n\n",
			m.ID, m.CreatedAt.Local().Format("Mon Jan 2 15:04:05 2006 -0700"), m.Message)
	}
	return nil
}

func runBranch(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("branch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	deleteBranch := fs.Bool("d", false, "delete a branch")
	if err := fs.Parse(args); err != nil {
		return err
	}
	r, err := repo.Open(".")
	if err != nil {
		return err
	}
	if *deleteBranch {
		if fs.NArg() != 1 {
			return errors.New("usage: mit branch -d <branch>")
		}
		if err := r.DeleteBranch(fs.Arg(0)); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Deleted branch %s\n", fs.Arg(0))
		return nil
	}
	if fs.NArg() > 2 {
		return errors.New("usage: mit branch [<branch> [<start-point>]]")
	}
	if fs.NArg() >= 1 {
		start := ""
		if fs.NArg() == 2 {
			start = fs.Arg(1)
		}
		if _, err := r.CreateBranch(fs.Arg(0), start); err != nil {
			return err
		}
		return nil
	}
	branches, current, err := r.Branches()
	if err != nil {
		return err
	}
	for _, branch := range branches {
		marker := "  "
		if branch == current {
			marker = "* "
		}
		fmt.Fprintln(stdout, marker+branch)
	}
	return nil
}

func runTag(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("tag", flag.ContinueOnError)
	fs.SetOutput(stderr)
	deleteTag := fs.Bool("d", false, "delete a tag")
	if err := fs.Parse(args); err != nil {
		return err
	}
	r, err := repo.Open(".")
	if err != nil {
		return err
	}
	if *deleteTag {
		if fs.NArg() != 1 {
			return errors.New("usage: mit tag -d <tag>")
		}
		if err := r.DeleteTag(fs.Arg(0)); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Deleted tag '%s'\n", fs.Arg(0))
		return nil
	}
	if fs.NArg() > 2 {
		return errors.New("usage: mit tag [<tag> [<commit>]]")
	}
	if fs.NArg() >= 1 {
		revision := ""
		if fs.NArg() == 2 {
			revision = fs.Arg(1)
		}
		if _, err := r.CreateTag(fs.Arg(0), revision); err != nil {
			return err
		}
		return nil
	}
	tags, err := r.Tags()
	if err != nil {
		return err
	}
	for _, tag := range tags {
		fmt.Fprintln(stdout, tag)
	}
	return nil
}

func runRemote(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("remote", flag.ContinueOnError)
	fs.SetOutput(stderr)
	verbose := fs.Bool("v", false, "show remote URLs")
	if err := fs.Parse(args); err != nil {
		return err
	}
	r, err := repo.Open(".")
	if err != nil {
		return err
	}
	switch {
	case fs.NArg() == 0:
		remotes, err := r.Remotes()
		if err != nil {
			return err
		}
		for _, remote := range remotes {
			if *verbose {
				fmt.Fprintf(stdout, "%s\t%s (fetch)\n%s\t%s (push)\n",
					remote.Name, remote.URL, remote.Name, remote.URL)
			} else {
				fmt.Fprintln(stdout, remote.Name)
			}
		}
		return nil
	case fs.Arg(0) == "add" && fs.NArg() == 3:
		return r.AddRemote(fs.Arg(1), fs.Arg(2))
	case (fs.Arg(0) == "remove" || fs.Arg(0) == "rm") && fs.NArg() == 2:
		return r.RemoveRemote(fs.Arg(1))
	case fs.Arg(0) == "get-url" && fs.NArg() == 2:
		remoteURL, err := r.RemoteURL(fs.Arg(1))
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, remoteURL)
		return nil
	default:
		return errors.New("usage: mit remote [-v] | add <name> <url> | remove <name> | get-url <name>")
	}
}

func runPush(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("push", flag.ContinueOnError)
	fs.SetOutput(stderr)
	force := fs.Bool("force", false, "force a non-fast-forward update")
	forceShort := fs.Bool("f", false, "force a non-fast-forward update")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 2 {
		return errors.New("usage: mit push [--force] [<remote> [<branch>]]")
	}
	remote, branch := "origin", ""
	if fs.NArg() >= 1 {
		remote = fs.Arg(0)
	}
	if fs.NArg() == 2 {
		branch = fs.Arg(1)
	}
	r, err := repo.Open(".")
	if err != nil {
		return err
	}
	result, err := r.Push(ctx, remote, branch, *force || *forceShort)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "To %s\n   %s -> %s (%d objects, %s; %d snapshots)\n",
		remote, shortID(result.Commit), result.Branch, result.ObjectsTransferred,
		repo.FormatBytes(result.ObjectBytes), result.Snapshots)
	return nil
}

func runPull(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("pull", flag.ContinueOnError)
	fs.SetOutput(stderr)
	rebase := fs.Bool("rebase", false, "rebase the current branch on top of the remote head")
	ffOnly := fs.Bool("ff-only", false, "fail unless the pull is a fast-forward")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *rebase && *ffOnly {
		return errors.New("cannot combine --rebase and --ff-only")
	}
	if fs.NArg() > 2 {
		return errors.New("usage: mit pull [--rebase|--ff-only] [<remote> [<branch>]]")
	}
	remote, branch := "origin", ""
	if fs.NArg() >= 1 {
		remote = fs.Arg(0)
	}
	if fs.NArg() == 2 {
		branch = fs.Arg(1)
	}
	r, err := repo.Open(".")
	if err != nil {
		return err
	}
	strategy := repo.PullMerge
	if *rebase {
		strategy = repo.PullRebase
	} else if *ffOnly {
		strategy = repo.PullFFOnly
	}
	result, err := r.PullWithStrategy(ctx, remote, branch, strategy)
	if err != nil {
		var conflict *repo.MergeConflictError
		if errors.As(err, &conflict) && conflict.Text {
			for _, path := range conflict.Paths {
				fmt.Fprintf(stderr, "CONFLICT (content): Merge conflict in %s\n", path)
			}
			fmt.Fprintln(stderr, "Automatic merge failed; fix conflicts, 'mit add' the resolved files, and then 'mit commit'.")
		}
		return err
	}
	fmt.Fprintf(stdout, "From %s\n   %s -> %s (%d objects, %s; %d snapshots)\n",
		remote, shortID(result.Commit), result.Branch, result.ObjectsTransferred,
		repo.FormatBytes(result.ObjectBytes), result.Snapshots)
	return nil
}

func runRebase(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("rebase", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: mit rebase <onto>")
	}
	r, err := repo.Open(".")
	if err != nil {
		return err
	}
	result, err := r.Rebase(ctx, fs.Arg(0))
	if err != nil {
		var conflict *repo.MergeConflictError
		if errors.As(err, &conflict) {
			fmt.Fprintf(stderr, "rebase conflict in %v; resolve manually (rebase state is not kept yet)\n", conflict.Paths)
		}
		return err
	}
	switch {
	case result.UpToDate:
		fmt.Fprintln(stdout, "Current branch is up to date.")
	case result.FastForward:
		fmt.Fprintf(stdout, "Fast-forwarded to %s\n", shortID(result.Manifest.ID))
	default:
		fmt.Fprintf(stdout, "Successfully rebased on %s (%d commits rewritten)\n",
			shortID(result.Manifest.ID), result.Rewritten)
	}
	return nil
}

func runServe(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", "127.0.0.1:8080", "listen address")
	token := fs.String("token", os.Getenv("MIT_TOKEN"), "Bearer token")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: mit serve [--listen address] [--token token]")
	}
	r, err := repo.Open(".")
	if err != nil {
		return err
	}
	defer r.Close()
	server := &http.Server{
		Addr:              *listen,
		Handler:           r.HTTPHandler(repo.ServerOptions{Token: *token}),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	serverCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-serverCtx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()
	fmt.Fprintf(stdout, "MIT server listening on %s\n", *listen)
	err = server.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func runDiff(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("diff", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cached := fs.Bool("cached", false, "compare staged changes")
	staged := fs.Bool("staged", false, "synonym for --cached")
	stat := fs.Bool("stat", false, "show a diffstat")
	nameOnly := fs.Bool("name-only", false, "show only changed paths")
	nameStatus := fs.Bool("name-status", false, "show changed paths and status")
	if err := fs.Parse(args); err != nil {
		return err
	}
	r, err := repo.Open(".")
	if err != nil {
		return err
	}
	entries, err := r.Diff(ctx, fs.Args(), *cached || *staged)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		switch {
		case *nameOnly:
			fmt.Fprintln(stdout, entry.Path)
		case *nameStatus:
			fmt.Fprintf(stdout, "%s\t%s\n", entry.Code, entry.Path)
		case *stat:
			fmt.Fprintf(stdout, " %s | %s -> %s\n", entry.Path,
				repo.FormatBytes(entry.OldSize), repo.FormatBytes(entry.NewSize))
		default:
			fmt.Fprintf(stdout, "diff --mit a/%s b/%s\nBinary files differ (%s -> %s)\n",
				entry.Path, entry.Path, repo.FormatBytes(entry.OldSize), repo.FormatBytes(entry.NewSize))
		}
	}
	return nil
}

func runReset(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("reset", flag.ContinueOnError)
	fs.SetOutput(stderr)
	soft := fs.Bool("soft", false, "reset only HEAD")
	mixed := fs.Bool("mixed", false, "reset HEAD and index")
	hard := fs.Bool("hard", false, "reset HEAD, index, and working tree")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return errors.New("usage: mit reset [--soft|--mixed|--hard] [<commit>]")
	}
	selected := 0
	for _, enabled := range []bool{*soft, *mixed, *hard} {
		if enabled {
			selected++
		}
	}
	if selected > 1 {
		return errors.New("cannot combine reset modes")
	}
	mode := repo.ResetMixed
	if *soft {
		mode = repo.ResetSoft
	} else if *hard {
		mode = repo.ResetHard
	}
	revision := "HEAD"
	if fs.NArg() == 1 {
		revision = fs.Arg(0)
	}
	r, err := repo.Open(".")
	if err != nil {
		return err
	}
	manifest, err := r.Reset(ctx, revision, mode)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "HEAD is now at %s %s\n", shortID(manifest.ID), manifest.Message)
	return nil
}

func runMerge(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	var revision, message string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-m":
			if i+1 >= len(args) {
				return errors.New("option -m requires an argument")
			}
			i++
			message = args[i]
		default:
			if strings.HasPrefix(args[i], "-") || revision != "" {
				return errors.New("usage: mit merge [-m <message>] <commit>")
			}
			revision = args[i]
		}
	}
	if revision == "" {
		return errors.New("usage: mit merge [-m <message>] <commit>")
	}
	r, err := repo.Open(".")
	if err != nil {
		return err
	}
	result, err := r.Merge(ctx, revision, message)
	if err != nil {
		var conflict *repo.MergeConflictError
		if errors.As(err, &conflict) {
			if conflict.Text {
				for _, path := range conflict.Paths {
					fmt.Fprintf(stderr, "CONFLICT (content): Merge conflict in %s\n", path)
				}
				fmt.Fprintln(stderr, "Automatic merge failed; fix conflicts, 'mit add' the resolved files, and then 'mit commit'.")
			} else {
				fmt.Fprintln(stderr, "CONFLICT (binary): both sides modified:")
				for _, path := range conflict.Paths {
					fmt.Fprintln(stderr, "  "+path)
				}
			}
		}
		return err
	}
	switch {
	case result.FastForward:
		fmt.Fprintf(stdout, "Fast-forward to %s\n", shortID(result.Manifest.ID))
	case result.AlreadyMerged:
		fmt.Fprintln(stdout, "Already up to date.")
	default:
		fmt.Fprintf(stdout, "Merge made commit %s\n", shortID(result.Manifest.ID))
	}
	return nil
}

func runCheckout(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("checkout", flag.ContinueOnError)
	fs.SetOutput(stderr)
	force := fs.Bool("f", false, "force checkout and discard local changes")
	forceLong := fs.Bool("force", false, "force checkout and discard local changes")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: mit checkout [-f] <commit>")
	}
	r, err := repo.Open(".")
	if err != nil {
		return err
	}
	m, err := r.Checkout(ctx, fs.Arg(0), *force || *forceLong)
	if err != nil {
		return err
	}
	head, _ := r.Head()
	if head.Branch != "" {
		fmt.Fprintf(stdout, "Switched to branch '%s'\n", head.Branch)
	} else {
		fmt.Fprintf(stdout, "HEAD is now at %s %s\n", shortID(m.ID), m.Message)
	}
	return nil
}

func runCountObjects(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("count-objects", flag.ContinueOnError)
	fs.SetOutput(stderr)
	verbose := fs.Bool("v", false, "be verbose")
	if err := fs.Parse(args); err != nil {
		return err
	}
	r, err := repo.Open(".")
	if err != nil {
		return err
	}
	s, err := r.Stats()
	if err != nil {
		return err
	}
	if *verbose {
		fmt.Fprintf(stdout, "count: %d\nsize: %s\nsnapshots: %d\nlogical-size: %s\ndedup-ratio: %.2fx\n",
			s.Objects, repo.FormatBytes(s.StoredBytes), s.Snapshots,
			repo.FormatBytes(s.LogicalBytes), s.DedupRatio())
	} else {
		fmt.Fprintf(stdout, "%d objects, %s\n", s.Objects, repo.FormatBytes(s.StoredBytes))
	}
	return nil
}

func runFsck(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	r, err := repo.Open(".")
	if err != nil {
		return err
	}
	result, err := r.Verify(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Verified %d snapshots and %d objects\n", result.Snapshots, result.Objects)
	return nil
}

func runGC(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("gc", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dryRun := fs.Bool("dry-run", false, "show what would be removed")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: mit gc [--dry-run]")
	}
	r, err := repo.Open(".")
	if err != nil {
		return err
	}
	result, err := r.GC(ctx, *dryRun)
	if err != nil {
		return err
	}
	action := "Removed"
	if result.DryRun {
		action = "Would remove"
	}
	fmt.Fprintf(stdout, "%s %d unreachable objects (%s); %d objects reachable\n",
		action, result.RemovedObjects, repo.FormatBytes(result.ReclaimedBytes), result.ReachableObjects)
	return nil
}

func runRepack(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("repack", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: mit repack")
	}
	r, err := repo.Open(".")
	if err != nil {
		return err
	}
	result, err := r.Repack(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Packed %d objects into %s pack + %s index; removed %d loose objects\n",
		result.Objects, repo.FormatBytes(result.PackBytes),
		repo.FormatBytes(result.IndexBytes), result.LooseRemoved)
	return nil
}

func runStash(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	r, err := repo.Open(".")
	if err != nil {
		return err
	}
	subcommand := "push"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		subcommand = args[0]
		args = args[1:]
	}
	switch subcommand {
	case "push", "save":
		fs := flag.NewFlagSet("stash "+subcommand, flag.ContinueOnError)
		fs.SetOutput(stderr)
		message := fs.String("m", "", "stash message")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return errors.New("usage: mit stash [push|save] [-m <message>]")
		}
		entry, saved, err := r.StashPush(ctx, *message)
		if err != nil {
			return err
		}
		if !saved {
			fmt.Fprintln(stdout, "No local changes to save")
			return nil
		}
		fmt.Fprintf(stdout, "Saved working directory and index state %s\n", entry.Message)
		return nil
	case "list":
		if len(args) != 0 {
			return errors.New("usage: mit stash list")
		}
		entries, err := r.StashList()
		if err != nil {
			return err
		}
		for i, entry := range entries {
			fmt.Fprintf(stdout, "stash@{%d}: %s\n", i, entry.Message)
		}
		return nil
	case "pop", "apply", "drop":
		fs := flag.NewFlagSet("stash "+subcommand, flag.ContinueOnError)
		fs.SetOutput(stderr)
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() > 1 {
			return fmt.Errorf("usage: mit stash %s [<index>]", subcommand)
		}
		position := 0
		if fs.NArg() == 1 {
			if _, err := fmt.Sscanf(fs.Arg(0), "%d", &position); err != nil {
				return fmt.Errorf("invalid stash index %q", fs.Arg(0))
			}
		}
		var entry repo.StashEntry
		switch subcommand {
		case "pop":
			entry, err = r.StashPop(ctx, position)
		case "apply":
			entry, err = r.StashApply(ctx, position)
		case "drop":
			entry, err = r.StashDrop(position)
		}
		if err != nil {
			var conflict *repo.MergeConflictError
			if errors.As(err, &conflict) && conflict.Text {
				for _, path := range conflict.Paths {
					fmt.Fprintf(stderr, "CONFLICT (content): Merge conflict in %s\n", path)
				}
				fmt.Fprintln(stderr, "The stash entry is kept; resolve the conflicts manually.")
			}
			return err
		}
		switch subcommand {
		case "pop":
			fmt.Fprintf(stdout, "Dropped stash@{%d} (%s)\n", position, shortID(entry.ID))
		case "apply":
			fmt.Fprintf(stdout, "Applied stash@{%d} (%s)\n", position, entry.Message)
		case "drop":
			fmt.Fprintf(stdout, "Dropped stash@{%d} (%s)\n", position, shortID(entry.ID))
		}
		return nil
	default:
		return fmt.Errorf("unknown stash subcommand %q; usage: mit stash [push|save [-m msg]|list|pop [<index>]|apply [<index>]|drop [<index>]]", subcommand)
	}
}

func shortID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, `usage: mit <command> [<args>]

These are common mit commands used in the same way as git:
  init [directory]             Create an empty mit repository
  clone <url> [directory]      Clone a repository into a new directory
  add [-A] <pathspec>...       Add file contents to the index
  status                       Show working tree status
  commit -m <message>          Record changes to the repository
  log                          Show commit logs
  branch                       List, create, or delete branches
  tag                          Create, list, or delete tags
  diff                         Show changes between trees
  reset                        Reset HEAD, index, or working tree
  merge                        Join two development histories
  rebase <onto>                Replay local commits on top of another commit
  stash                        Save and restore worktree states
  checkout [-f] <branch|commit> Switch branches or restore working tree files
  remote                       Manage remote repositories
  push                         Update remote refs and transfer missing blocks
  pull [--rebase|--ff-only]    Fetch and integrate the remote branch
  serve                        Serve MIT, Git smart HTTP, and Git LFS protocols
  count-objects [-v]           Count stored objects and their disk usage
  fsck                         Verify repository connectivity and validity
  gc [--dry-run]               Cleanup unnecessary files and optimize repository
  repack                       Pack loose objects into a compact archive
  version                      Show version information`)
}

func printStatus(w io.Writer, status repo.Status) {
	if status.Head == "" {
		fmt.Fprintln(w, "No commits yet")
	} else if status.Branch != "" {
		fmt.Fprintf(w, "On branch %s\n", status.Branch)
	} else {
		fmt.Fprintf(w, "HEAD detached at %s\n", shortID(status.Head))
	}
	if len(status.Staged) > 0 {
		fmt.Fprintln(w, "\nChanges to be committed:")
		for _, change := range status.Staged {
			fmt.Fprintf(w, "  %s: %s\n", changeName(change.Code), change.Path)
		}
	}
	if len(status.Unstaged) > 0 {
		fmt.Fprintln(w, "\nChanges not staged for commit:")
		for _, change := range status.Unstaged {
			fmt.Fprintf(w, "  %s: %s\n", changeName(change.Code), change.Path)
		}
	}
	if len(status.Untracked) > 0 {
		fmt.Fprintln(w, "\nUntracked files:")
		for _, path := range status.Untracked {
			fmt.Fprintf(w, "  %s\n", path)
		}
	}
	if len(status.Staged) == 0 && len(status.Unstaged) == 0 && len(status.Untracked) == 0 {
		fmt.Fprintln(w, "nothing to commit, working tree clean")
	}
}

func changeName(code string) string {
	switch code {
	case "A":
		return "new file"
	case "D":
		return "deleted"
	default:
		return "modified"
	}
}
