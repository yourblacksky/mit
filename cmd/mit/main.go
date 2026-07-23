package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/hj/mit/internal/repo"
)

var version = "dev"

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
	case "init":
		fs := flag.NewFlagSet("init", flag.ContinueOnError)
		fs.SetOutput(stderr)
		if err := fs.Parse(args[1:]); err != nil {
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
	case "add":
		fs := flag.NewFlagSet("add", flag.ContinueOnError)
		fs.SetOutput(stderr)
		all := fs.Bool("A", false, "stage all changes")
		allLong := fs.Bool("all", false, "stage all changes")
		if err := fs.Parse(args[1:]); err != nil {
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
	case "commit":
		fs := flag.NewFlagSet("commit", flag.ContinueOnError)
		fs.SetOutput(stderr)
		message := fs.String("m", "", "snapshot message")
		if err := fs.Parse(args[1:]); err != nil {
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
	case "status":
		fs := flag.NewFlagSet("status", flag.ContinueOnError)
		fs.SetOutput(stderr)
		if err := fs.Parse(args[1:]); err != nil {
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
	case "log":
		fs := flag.NewFlagSet("log", flag.ContinueOnError)
		fs.SetOutput(stderr)
		if err := fs.Parse(args[1:]); err != nil {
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
	case "branch":
		fs := flag.NewFlagSet("branch", flag.ContinueOnError)
		fs.SetOutput(stderr)
		deleteBranch := fs.Bool("d", false, "delete a branch")
		if err := fs.Parse(args[1:]); err != nil {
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
	case "tag":
		fs := flag.NewFlagSet("tag", flag.ContinueOnError)
		fs.SetOutput(stderr)
		deleteTag := fs.Bool("d", false, "delete a tag")
		if err := fs.Parse(args[1:]); err != nil {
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
	case "diff":
		fs := flag.NewFlagSet("diff", flag.ContinueOnError)
		fs.SetOutput(stderr)
		cached := fs.Bool("cached", false, "compare staged changes")
		staged := fs.Bool("staged", false, "synonym for --cached")
		stat := fs.Bool("stat", false, "show a diffstat")
		nameOnly := fs.Bool("name-only", false, "show only changed paths")
		nameStatus := fs.Bool("name-status", false, "show changed paths and status")
		if err := fs.Parse(args[1:]); err != nil {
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
	case "reset":
		fs := flag.NewFlagSet("reset", flag.ContinueOnError)
		fs.SetOutput(stderr)
		soft := fs.Bool("soft", false, "reset only HEAD")
		mixed := fs.Bool("mixed", false, "reset HEAD and index")
		hard := fs.Bool("hard", false, "reset HEAD, index, and working tree")
		if err := fs.Parse(args[1:]); err != nil {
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
	case "checkout":
		fs := flag.NewFlagSet("checkout", flag.ContinueOnError)
		fs.SetOutput(stderr)
		force := fs.Bool("f", false, "force checkout and discard local changes")
		forceLong := fs.Bool("force", false, "force checkout and discard local changes")
		if err := fs.Parse(args[1:]); err != nil {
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
	case "count-objects":
		fs := flag.NewFlagSet("count-objects", flag.ContinueOnError)
		fs.SetOutput(stderr)
		verbose := fs.Bool("v", false, "be verbose")
		if err := fs.Parse(args[1:]); err != nil {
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
	case "fsck":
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
	case "gc":
		fs := flag.NewFlagSet("gc", flag.ContinueOnError)
		fs.SetOutput(stderr)
		dryRun := fs.Bool("dry-run", false, "show what would be removed")
		if err := fs.Parse(args[1:]); err != nil {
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
	case "repack":
		fs := flag.NewFlagSet("repack", flag.ContinueOnError)
		fs.SetOutput(stderr)
		if err := fs.Parse(args[1:]); err != nil {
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
	default:
		return fmt.Errorf("unknown command %q; run 'mit help'", args[0])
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
  add [-A] <pathspec>...       Add file contents to the index
  status                       Show working tree status
  commit -m <message>          Record changes to the repository
  log                          Show commit logs
  branch                       List, create, or delete branches
  tag                          Create, list, or delete tags
  diff                         Show changes between trees
  reset                        Reset HEAD, index, or working tree
  checkout [-f] <branch|commit> Switch branches or restore working tree files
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
