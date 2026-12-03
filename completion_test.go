package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestCompletionZsh(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	if err := cmdCompletion(&buf, "zsh"); err != nil {
		t.Fatalf("completion: %v", err)
	}
	out := buf.String()
	for _, marker := range []string{
		"#compdef tg",
		"_tg()",
		"__tg_tasks",
		"compdef _tg tg",
		"tg tasks --json",
		// Every command and alias accepted by run() must be offered.
		"'auth:", "'add:", "'mod:", "'del:", "'cut:", "\"current:", "\"status:",
		"\"today:", "\"list:", "\"ls:", "\"daily:", "'tasks:", "'grep:", "'projects:",
		"\"update:", "'push:", "\"pull:", "'total:", "'default:",
		"'completion:", "'help:",
		// `projects` has a subcommand of its own.
		"__tg_projects_cmds", "'update:sync all workspace projects'",
		// Per-command argument handling for the commands with flags.
		"        add)", "        mod)", "        del)",
		"        current|status|push)", "        today|list|ls)", "        daily)",
		"        tasks)", "        grep)", "        projects)", "        update)",
		"        pull)", "        total)", "        default)",
		"        completion)",
		"--desc[", "--description[", "--json[", "--all[", "--since[", "--days[",
		// `add`/`mod` take the day the entry belongs to.
		"--date[",
		// `pull` widens its default today-only window with -a/--all.
		"--all[pull this month", "-a[pull this month",
		// `daily` measures each day against -t/--target.
		"--target[target hours", "-t[target hours",
		// `daily` can drop today with -n/--no-today.
		"--no-today[", "-n[exclude today",
		// `daily` reveals days booked ahead with -a/--all.
		"--all[show all days", "-a[show all days",
		// Every fragment-taking command offers -1/--first.
		"-1[", "--first[",
	} {
		if !strings.Contains(out, marker) {
			t.Errorf("completion script missing %q", marker)
		}
	}
	// start/stop and the old update-projects spelling are gone: the script must
	// not offer them any more.
	for _, gone := range []string{
		"'start:", "'stop:", "        start)", "        stop)",
		"update-projects",
	} {
		if strings.Contains(out, gone) {
			t.Errorf("completion script still offers %q", gone)
		}
	}
}

// TestCompletionCoversDispatch pins the completion script to run()'s dispatch
// switch: every command word there must appear in the script's command list.
func TestCompletionCoversDispatch(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	if err := cmdCompletion(&buf, "zsh"); err != nil {
		t.Fatalf("completion: %v", err)
	}
	out := buf.String()
	for _, cmd := range []string{
		"auth", "add", "mod", "del", "cut", "current", "status", "today", "list",
		"ls", "daily", "tasks", "grep", "projects", "update", "push",
		"pull", "total", "default", "completion", "help",
	} {
		if !strings.Contains(out, "'"+cmd+":") && !strings.Contains(out, `"`+cmd+":") {
			t.Errorf("completion script does not offer command %q", cmd)
		}
	}
}

// completionBlocks splits the completion script into its per-command argument
// blocks, keyed by command word. The blocks are the "        <words>)" labels of
// the script's case statement, so a label with no space in it starts one and
// everything up to the next label belongs to it; that is what lets a test assert
// which flags ONE command offers rather than only that the script mentions them
// somewhere.
func completionBlocks(script string) map[string]string {
	blocks := map[string]string{}
	var label string
	for _, line := range strings.Split(script, "\n") {
		if trimmed := strings.TrimPrefix(line, "        "); trimmed != line &&
			strings.HasSuffix(trimmed, ")") && !strings.Contains(trimmed, " ") {
			label = strings.TrimSuffix(trimmed, ")")
			continue
		}
		if label != "" {
			blocks[label] += line + "\n"
		}
	}
	return blocks
}

// TestCompletionOffersFirstFlag pins -1/--first to the commands that resolve a
// name fragment (see bindFirstFlag): each of their `_arguments` blocks must
// offer both spellings, and the commands without a fragment must not.
func TestCompletionOffersFirstFlag(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	if err := cmdCompletion(&buf, "zsh"); err != nil {
		t.Fatalf("completion: %v", err)
	}
	blocks := completionBlocks(buf.String())
	for _, cmd := range []string{"add", "grep", "update", "pull", "total", "default"} {
		block, ok := blocks[cmd]
		if !ok {
			t.Fatalf("completion script has no %q block", cmd)
		}
		for _, want := range []string{"'-1[", "'--first["} {
			if !strings.Contains(block, want) {
				t.Errorf("%s block missing %q:\n%s", cmd, want, block)
			}
		}
	}
	for _, cmd := range []string{"mod", "del", "tasks", "daily"} {
		if strings.Contains(blocks[cmd], "'-1[") {
			t.Errorf("%s takes no fragment, it should not offer -1:\n%s", cmd, blocks[cmd])
		}
	}
}

// TestCompletionOffersDateFlag pins --date to the two commands that take it
// (see bindDateFlag): `add` and `mod` are the only ones that write an entry to a
// particular day, and both must complete it as a date. The other commands must
// not offer it — `pull`/`total` take a window start, which is --since.
func TestCompletionOffersDateFlag(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	if err := cmdCompletion(&buf, "zsh"); err != nil {
		t.Fatalf("completion: %v", err)
	}
	blocks := completionBlocks(buf.String())
	for _, cmd := range []string{"add", "mod"} {
		block, ok := blocks[cmd]
		if !ok {
			t.Fatalf("completion script has no %q block", cmd)
		}
		if !strings.Contains(block, "'--date[") {
			t.Errorf("%s block missing --date:\n%s", cmd, block)
		}
		if !strings.Contains(block, "YYYY-MM-DD") {
			t.Errorf("%s block should name the date format:\n%s", cmd, block)
		}
	}
	for _, cmd := range []string{"del", "tasks", "grep", "daily", "pull", "total", "update"} {
		if strings.Contains(blocks[cmd], "'--date[") {
			t.Errorf("%s does not take --date, it should not offer one:\n%s", cmd, blocks[cmd])
		}
	}
}

// TestCompletionOffersNoPullFlag pins --no-pull to the commands that pull
// before editing (`add`/`mod`/`del`/`cut`) and to nothing else.
func TestCompletionOffersNoPullFlag(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	if err := cmdCompletion(&buf, "zsh"); err != nil {
		t.Fatalf("completion: %v", err)
	}
	blocks := completionBlocks(buf.String())
	for _, cmd := range []string{"add", "mod", "del", "cut"} {
		block, ok := blocks[cmd]
		if !ok {
			t.Fatalf("completion script has no %q block", cmd)
		}
		if !strings.Contains(block, "'--no-pull[") {
			t.Errorf("%s block missing --no-pull:\n%s", cmd, block)
		}
	}
	for _, cmd := range []string{"pull", "push", "total", "update", "tasks"} {
		if strings.Contains(blocks[cmd], "--no-pull") {
			t.Errorf("%s does not take --no-pull, it should not offer one:\n%s", cmd, blocks[cmd])
		}
	}
}

// TestCompletionOffersNoTodayFlag pins -n/--no-today to `tg daily`, the one
// command that can drop today from its listing, and to nothing else: `update`
// spells -n differently (its --days alias), so no other block may offer the
// --no-today long form.
func TestCompletionOffersNoTodayFlag(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	if err := cmdCompletion(&buf, "zsh"); err != nil {
		t.Fatalf("completion: %v", err)
	}
	blocks := completionBlocks(buf.String())
	daily, ok := blocks["daily"]
	if !ok {
		t.Fatalf("completion script has no daily block")
	}
	for _, want := range []string{"'--no-today[", "'-n["} {
		if !strings.Contains(daily, want) {
			t.Errorf("daily block missing %q:\n%s", want, daily)
		}
	}
	for cmd, block := range blocks {
		if cmd == "daily" {
			continue
		}
		if strings.Contains(block, "--no-today[") {
			t.Errorf("%s does not exclude today, it should not offer --no-today:\n%s", cmd, block)
		}
	}
}

// TestCompletionOffersThisMonthFlag pins -m/--this-month to `tg total`, the one
// command that narrows its window to the current calendar month with it (`pull`
// spells "this month" as --all/-a), so no other block may offer the long form.
func TestCompletionOffersThisMonthFlag(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	if err := cmdCompletion(&buf, "zsh"); err != nil {
		t.Fatalf("completion: %v", err)
	}
	blocks := completionBlocks(buf.String())
	total, ok := blocks["total"]
	if !ok {
		t.Fatalf("completion script has no total block")
	}
	for _, want := range []string{"'--this-month[", "'-m["} {
		if !strings.Contains(total, want) {
			t.Errorf("total block missing %q:\n%s", want, total)
		}
	}
	for cmd, block := range blocks {
		if cmd == "total" {
			continue
		}
		if strings.Contains(block, "--this-month[") {
			t.Errorf("%s does not take --this-month, it should not offer one:\n%s", cmd, block)
		}
	}
}

// TestCompletionOffersDefaultCommand pins `tg default`'s block: it completes the
// project fragment from the catalog (like `update`), offers --clear and --json,
// and --clear stays specific to it.
func TestCompletionOffersDefaultCommand(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	if err := cmdCompletion(&buf, "zsh"); err != nil {
		t.Fatalf("completion: %v", err)
	}
	blocks := completionBlocks(buf.String())
	block, ok := blocks["default"]
	if !ok {
		t.Fatalf("completion script has no default block")
	}
	for _, want := range []string{"'--clear[", "'--json[", "__tg_project_names"} {
		if !strings.Contains(block, want) {
			t.Errorf("default block missing %q:\n%s", want, block)
		}
	}
	for cmd, b := range blocks {
		if cmd != "default" && strings.Contains(b, "--clear[") {
			t.Errorf("%s does not take --clear, it should not offer one:\n%s", cmd, b)
		}
	}
}

func TestCompletionUnsupportedShell(t *testing.T) {
	t.Parallel()
	for _, shell := range []string{"", "bash", "fish"} {
		var buf bytes.Buffer
		if err := cmdCompletion(&buf, shell); err == nil {
			t.Errorf("completion %q: expected error", shell)
		}
	}
}
