package cli

import (
	"bytes"
	"runtime"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/experimental"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/cmd/entire/cli/versioninfo"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestVersionFlag_OutputMatchesVersionCmd(t *testing.T) {
	t.Parallel()

	// Run "entire --version"
	root := NewRootCmd()
	var flagOut bytes.Buffer
	root.SetOut(&flagOut)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"--version"})
	if err := root.Execute(); err != nil {
		t.Fatalf("entire --version failed: %v", err)
	}

	// Run "entire version"
	root2 := NewRootCmd()
	var cmdOut bytes.Buffer
	root2.SetOut(&cmdOut)
	root2.SetErr(&bytes.Buffer{})
	root2.SetArgs([]string{"version"})
	if err := root2.Execute(); err != nil {
		t.Fatalf("entire version failed: %v", err)
	}

	if flagOut.String() != cmdOut.String() {
		t.Errorf("output mismatch:\n--version: %q\nversion:   %q", flagOut.String(), cmdOut.String())
	}
}

func TestVersionFlag_ContainsExpectedInfo(t *testing.T) {
	t.Parallel()

	root := NewRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"--version"})
	if err := root.Execute(); err != nil {
		t.Fatalf("entire --version failed: %v", err)
	}

	output := out.String()

	checks := []struct {
		name     string
		contains string
	}{
		{"version number", versioninfo.Version},
		{"go version", runtime.Version()},
		{"os", runtime.GOOS},
		{"arch", runtime.GOARCH},
	}
	for _, c := range checks {
		if !strings.Contains(output, c.contains) {
			t.Errorf("--version output missing %s (%q):\n%s", c.name, c.contains, output)
		}
	}
}

func TestPersistentPostRun_SkipsHiddenParent(t *testing.T) {
	t.Parallel()

	root := NewRootCmd()

	// Find the leaf command: entire hooks git post-rewrite
	// This exercises the real command tree where "hooks" is Hidden but its descendants are not.
	leaf, _, err := root.Find([]string{"hooks", "git", "post-rewrite"})
	if err != nil {
		t.Fatalf("could not find hooks git post-rewrite command: %v", err)
	}

	if leaf.Hidden {
		t.Fatal("leaf command should not be hidden itself — the test validates parent-chain detection")
	}

	// Walk the parent chain (excluding root) and confirm at least one ancestor is hidden.
	foundHidden := false
	for c := leaf.Parent(); c != nil && c != root; c = c.Parent() {
		if c.Hidden {
			foundHidden = true
			break
		}
	}
	if !foundHidden {
		t.Fatal("expected at least one hidden ancestor between the leaf and root")
	}
}

func TestPersistentPostRun_ParentHiddenWalk(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		buildTree  func() *cobra.Command // returns the leaf command to test
		wantHidden bool
	}{
		{
			name: "leaf hidden",
			buildTree: func() *cobra.Command {
				root := &cobra.Command{Use: "root"}
				child := &cobra.Command{Use: "child", Hidden: true}
				root.AddCommand(child)
				return child
			},
			wantHidden: true,
		},
		{
			name: "parent hidden, leaf visible",
			buildTree: func() *cobra.Command {
				root := &cobra.Command{Use: "root"}
				parent := &cobra.Command{Use: "parent", Hidden: true}
				leaf := &cobra.Command{Use: "leaf"}
				root.AddCommand(parent)
				parent.AddCommand(leaf)
				return leaf
			},
			wantHidden: true,
		},
		{
			name: "grandparent hidden, leaf visible",
			buildTree: func() *cobra.Command {
				root := &cobra.Command{Use: "root"}
				gp := &cobra.Command{Use: "gp", Hidden: true}
				parent := &cobra.Command{Use: "parent"}
				leaf := &cobra.Command{Use: "leaf"}
				root.AddCommand(gp)
				gp.AddCommand(parent)
				parent.AddCommand(leaf)
				return leaf
			},
			wantHidden: true,
		},
		{
			name: "no hidden ancestor",
			buildTree: func() *cobra.Command {
				root := &cobra.Command{Use: "root"}
				parent := &cobra.Command{Use: "parent"}
				leaf := &cobra.Command{Use: "leaf"}
				root.AddCommand(parent)
				parent.AddCommand(leaf)
				return leaf
			},
			wantHidden: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cmd := tt.buildTree()

			// Replicate the parent-walk logic from PersistentPostRun
			gotHidden := false
			for c := cmd; c != nil; c = c.Parent() {
				if c.Hidden {
					gotHidden = true
					break
				}
			}

			if gotHidden != tt.wantHidden {
				t.Errorf("isHidden = %v, want %v", gotHidden, tt.wantHidden)
			}
		})
	}
}

func TestRoot_NounGroupShorthandsUseCobraAliases(t *testing.T) {
	t.Parallel()

	tests := []struct {
		alias     string
		canonical string
	}{
		{alias: "sessions", canonical: "session"},
		{alias: "cp", canonical: "checkpoint"},
		{alias: "checkpoints", canonical: "checkpoint"},
	}

	for _, tt := range tests {
		t.Run(tt.alias, func(t *testing.T) {
			t.Parallel()

			root := NewRootCmd()
			cmd, _, err := root.Find([]string{tt.alias})
			if err != nil {
				t.Fatalf("root.Find(%q): %v", tt.alias, err)
			}
			if cmd.Name() != tt.canonical {
				t.Fatalf("alias %q resolved to %q, want %q", tt.alias, cmd.Name(), tt.canonical)
			}
			if !containsString(cmd.Aliases, tt.alias) {
				t.Fatalf("%q should be registered in %q Aliases, got %v", tt.alias, tt.canonical, cmd.Aliases)
			}
			for _, direct := range root.Commands() {
				if direct.Name() == tt.alias {
					t.Fatalf("%q should be a Cobra alias, not a duplicate root command", tt.alias)
				}
			}
		})
	}
}

func TestSearchIsVisibleAtTopLevelAndUnderCheckpoint(t *testing.T) {
	t.Parallel()

	root := NewRootCmd()

	checkpointSearch, _, err := root.Find([]string{"checkpoint", "search"})
	if err != nil {
		t.Fatalf("find checkpoint search: %v", err)
	}
	if checkpointSearch.Hidden {
		t.Fatal("checkpoint search should be visible in checkpoint help")
	}

	// The top-level `entire search` is the canonical spelling: visible in
	// every build (not experimental-gated) and grouped with sessions.
	topLevelSearch, _, err := root.Find([]string{"search"})
	if err != nil {
		t.Fatalf("find top-level search: %v", err)
	}
	if topLevelSearch.Hidden {
		t.Fatal("top-level search should be visible in every build")
	}
	if topLevelSearch.GroupID != groupSessions {
		t.Fatalf("top-level search GroupID = %q, want %q", topLevelSearch.GroupID, groupSessions)
	}
}

func TestRoot_VisibleCommandsAreGrouped(t *testing.T) {
	t.Parallel()

	// Commands intentionally left out of any group. version, labs, agent-help,
	// changelog, and help render under cobra's "Additional Commands"; completion is
	// allowlisted for completeness but never renders (hidden via
	// CompletionOptions.HiddenDefaultCmd in NewRootCmd).
	ungrouped := map[string]bool{
		"changelog":  true,
		"version":    true,
		"labs":       true,
		"agent-help": true,
		"help":       true,
		"completion": true,
	}

	wantGroups := map[string]string{
		"enable":     groupSetup,
		"disable":    groupSetup,
		"configure":  groupSetup,
		"agent":      groupSetup,
		"plugin":     groupSetup,
		"status":     groupSetup,
		"doctor":     groupSetup,
		"clean":      groupSetup,
		"session":    groupSessions,
		"checkpoint": groupSessions,
		"search":     groupSessions,
		"recap":      groupSessions,
		"activity":   groupSessions,
		"dispatch":   groupSessions,
		"login":      groupAccount,
		"logout":     groupAccount,
		"auth":       groupAccount,
		"trail":      groupTrails,
		"cluster":    groupControlPlane,
		"org":        groupControlPlane,
		"project":    groupControlPlane,
		"repo":       groupControlPlane,
		"api":        groupControlPlane,

		"service-account": groupControlPlane,
	}

	root := NewRootCmd()

	registered := make(map[string]bool)
	for _, g := range root.Groups() {
		registered[g.ID] = true
	}

	for _, c := range root.Commands() {
		if c.Hidden || c.Deprecated != "" {
			continue
		}
		// Experimental commands are grouped by experimental.Register (visible
		// only in developer/nightly builds) — not part of this table.
		if c.GroupID == experimental.GroupID {
			continue
		}
		name := c.Name()
		if ungrouped[name] {
			if c.GroupID != "" {
				t.Errorf("%q should stay ungrouped, got GroupID %q", name, c.GroupID)
			}
			continue
		}
		want, ok := wantGroups[name]
		if !ok {
			t.Errorf("visible command %q missing from group table; assign it a group or add it to the ungrouped allowlist", name)
			continue
		}
		if c.GroupID != want {
			t.Errorf("%q GroupID = %q, want %q", name, c.GroupID, want)
		}
		if !registered[want] {
			t.Errorf("group %q used by %q is not registered on root (cobra panics at Execute)", want, name)
		}
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// commandTrees builds every command tree a group can live in, keyed by a label
// for subtest names. NewRootCmd registers only one trail model, chosen at
// construction, so each model's trail tree is built separately and the root's
// own trail subtree is skipped.
var commandTrees = map[string]func() *cobra.Command{
	"root": NewRootCmd,
	"legacy-trails": func() *cobra.Command {
		root := &cobra.Command{Use: "entire"}
		root.AddCommand(newTrailCmdForMode(false))
		return root
	},
	"project-trails": func() *cobra.Command {
		root := &cobra.Command{Use: "entire"}
		root.AddCommand(newTrailCmdForMode(true))
		return root
	},
}

// lenientGroups are skipped by the group walk, with their subtrees.
var lenientGroups = map[string]string{
	// An older binary must not break hook configs a newer one wrote, so an
	// unknown hook verb under `entire hooks <agent>` stays a silent no-op.
	"hooks": "hook configs can name verbs this binary does not know",
	// Generated by cobra.
	"completion": "cobra's own command",
}

// groupsWithOwnRun do real work when run bare. The walk does not execute them:
// if one regressed to accepting a stray word, executing it would run the setup
// flow or doctor against the developer's checkout. It checks their argument
// validation directly instead, which is the step cobra runs before any hook.
var groupsWithOwnRun = map[string]bool{
	"entire agent":     true, // the setup / manage-agents flow
	"entire changelog": true, // prints the changelog
	"entire doctor":    true, // the doctor checks
}

// groupsTakingArgs take a positional argument of their own, so a word that is
// not a subcommand is an argument, not a typo. The walk skips them.
var groupsTakingArgs = map[string]string{
	"entire trail finding": "an optional trail selector for the finding dashboard",
}

// commandGroupPaths lists the path (names from below the root) of every
// command with subcommands in tree, skipping lenientGroups.
func commandGroupPaths(t *testing.T, tree *cobra.Command, skipTrail bool) [][]string {
	t.Helper()
	var groups [][]string
	var walk func(c *cobra.Command, path []string)
	walk = func(c *cobra.Command, path []string) {
		for _, sub := range c.Commands() {
			if _, lenient := lenientGroups[sub.Name()]; lenient && len(path) == 0 {
				continue
			}
			if skipTrail && len(path) == 0 && sub.Name() == cmdTrail {
				continue
			}
			subPath := append(append([]string(nil), path...), sub.Name())
			if sub.HasSubCommands() {
				groups = append(groups, subPath)
			}
			walk(sub, subPath)
		}
	}
	walk(tree, nil)
	return groups
}

// runDetachedGroup finds the group at path in a fresh tree, moves it under a
// bare parent, and runs it with args. Detaching keeps the root's persistent
// hooks (logger, settings, global hooks) out of the test; the group's own
// hooks still run.
func runDetachedGroup(t *testing.T, newTree func() *cobra.Command, path []string, args ...string) (string, error) {
	t.Helper()
	group, rest, err := newTree().Find(path)
	require.NoError(t, err)
	require.Empty(t, rest, "group %v not found", path)
	group.Parent().RemoveCommand(group)
	group.GroupID = "" // the root's help groups do not exist on the bare parent
	parent := &cobra.Command{Use: "entire"}
	parent.AddCommand(group)
	var out bytes.Buffer
	parent.SetOut(&out)
	parent.SetErr(&bytes.Buffer{})
	// SetArgs(nil) makes cobra read os.Args, which under `go test` is the test
	// binary's own flags.
	parent.SetArgs(append([]string{group.Name()}, args...))
	err = parent.ExecuteContext(t.Context())
	return out.String(), err
}

// TestCommandGroupsRejectUnknownSubcommands pins that every command group
// answers an unknown subcommand with an error instead of printing help and
// reporting success, so a typo in a script or an agent's tool call fails
// instead of looking like it worked. It walks the real command trees, so a new
// group is covered without being listed here.
//
// Each group runs under a parent, which is what the bug needs: cobra rejects an
// unknown subcommand only on a parentless command, and below that it returns
// flag.ErrHelp for any command with no RunE before it ever validates arguments.
// So NoArgs alone is a no-op on a group; it needs a RunE too (requireSubcommand).
func TestCommandGroupsRejectUnknownSubcommands(t *testing.T) {
	t.Parallel()

	seen := map[string]bool{}
	for label, newTree := range commandTrees {
		for _, path := range commandGroupPaths(t, newTree(), label == "root") {
			name := "entire " + strings.Join(path, " ")
			seen[name] = true
			if _, takesArgs := groupsTakingArgs[name]; takesArgs {
				continue
			}
			t.Run(label+"/"+strings.Join(path, "_"), func(t *testing.T) {
				t.Parallel()

				if groupsWithOwnRun[name] {
					group, _, err := newTree().Find(path)
					require.NoError(t, err)
					require.True(t, group.Runnable(), "%s: expected its own RunE", name)
					require.Error(t, group.ValidateArgs([]string{"definitely-not-a-subcommand"}),
						"%s: an unknown subcommand must fail instead of running the group", name)
					return
				}

				_, err := runDetachedGroup(t, newTree, path, "definitely-not-a-subcommand")
				require.ErrorContains(t, err, `unknown command "definitely-not-a-subcommand"`,
					"%s: an unknown subcommand must not report success", name)

				out, err := runDetachedGroup(t, newTree, path)
				require.NoError(t, err, "%s: the bare group must still print its help and succeed", name)
				require.Contains(t, out, "Usage:", "%s: the bare group must print its help", name)
			})
		}
	}

	// Guard the walk itself: an empty or truncated walk would pass vacuously.
	for _, want := range []string{"entire checkpoint", "entire session", "entire agent", "entire doctor", "entire plugin index", "entire trail comment"} {
		require.True(t, seen[want], "the group walk did not reach %q", want)
	}
}

// TestRepoGroupsPrintHelpOutsideARepository pins that a bare checkpoint or
// session group still prints its help where its verbs cannot run: outside a git
// repository and in a bare repository. requireSubcommand gives the group a RunE,
// which makes cobra run every persistent hook before it; requireWorktreeBelow
// exempts the bare group from the group's own repository check, and
// isBareHelpOnlyGroup keeps the root's hooks (config and `.entire` checks,
// telemetry, version check) out of it. It runs through NewRootCmd so the
// root's hooks are part of the test. The verbs must still refuse, and a typo
// must still fail.
//
// Not parallel: it changes the working directory.
func TestRepoGroupsPrintHelpOutsideARepository(t *testing.T) {
	runRoot := func(t *testing.T, args ...string) (string, error) {
		t.Helper()
		root := NewRootCmd()
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&bytes.Buffer{})
		root.SetArgs(args)
		err := root.ExecuteContext(t.Context())
		return out.String(), err
	}

	for _, location := range []struct {
		name  string
		setup func(t *testing.T, dir string)
	}{
		{name: "no repository", setup: func(*testing.T, string) {}},
		{name: "bare repository", setup: func(t *testing.T, dir string) {
			t.Helper()
			testutil.RunGit(t, dir, "init", "--bare", "-q")
		}},
	} {
		for _, group := range []string{cmdCheckpoint, cmdSession} {
			t.Run(location.name+"/"+group, func(t *testing.T) {
				dir := t.TempDir()
				location.setup(t, dir)
				t.Chdir(dir)
				paths.ClearWorktreeRootCache()
				session.ClearGitCommonDirCache()

				out, err := runRoot(t, group)
				require.NoError(t, err, "the bare group must print its help")
				require.Contains(t, out, "Usage:")

				_, err = runRoot(t, group, cmdList)
				require.Error(t, err, "a verb must still need a work tree")

				_, err = runRoot(t, group, "definitely-not-a-subcommand")
				require.ErrorContains(t, err, "unknown command", "a typo must fail here too")
			})
		}
	}
}
