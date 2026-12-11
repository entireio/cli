package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

func TestParseExplainRepoFlag(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, in, forge, owner, repo, wantErr string
	}{
		{name: "gh prefixed", in: "gh/acme/widgets", forge: "gh", owner: "acme", repo: "widgets"},
		{name: "leading slash", in: "/gh/acme/widgets", forge: "gh", owner: "acme", repo: "widgets"},
		{name: "lowercased", in: "gh/ACME/Widgets", forge: "gh", owner: "acme", repo: "widgets"},
		{name: "surrounding space", in: "  gh/acme/widgets  ", forge: "gh", owner: "acme", repo: "widgets"},
		{name: "native", in: "et/Acme/Widgets", forge: "et", owner: "acme", repo: "widgets"},
		{name: "native leading slash", in: "/et/acme/widgets", forge: "et", owner: "acme", repo: "widgets"},
		{name: "native clone url", in: "entire://aws-us-east-2.entire.io/et/Acme/Widgets", forge: "et", owner: "acme", repo: "widgets"},
		{name: "mirror clone url", in: "entire://aws-us-east-2.entire.io/gh/Acme/Widgets", forge: "gh", owner: "acme", repo: "widgets"},
		// `.git` is decoration on either spelling, so both forms of the native
		// ref name the suffix-free repo.
		{name: "native git suffix", in: "et/acme/widgets.git", forge: "et", owner: "acme", repo: "widgets"},
		{name: "native clone url git suffix", in: "entire://aws-us-east-2.entire.io/et/acme/widgets.git", forge: "et", owner: "acme", repo: "widgets"},
		{name: "empty", in: "", wantErr: "--repo requires a value"},
		{name: "missing forge", in: "acme/widgets", wantErr: "forge prefix is required"},
		{name: "bare word", in: "widgets", wantErr: "forge prefix is required"},
		// A repo ID is rejected rather than guessed at: the control plane and
		// the search index expose different identifiers for a repository.
		{name: "bare ulid", in: "01KVBJCWYA4YW6J5M9GP655HZ9", wantErr: "forge prefix is required"},
		{name: "github clone url", in: "https://github.com/acme/widgets", wantErr: "invalid --repo"},
		{name: "unsupported forge path", in: "gl/acme/widgets", wantErr: "forge prefix is required"},
		{name: "unsupported forge clone url", in: "entire://aws-us-east-2.entire.io/gl/acme/widgets", wantErr: "unsupported forge"},
		{name: "native clone url without host", in: "entire:///et/acme/widgets", wantErr: "invalid --repo"},
		{name: "malformed native path", in: "et/acme/widgets/extra", wantErr: "invalid --repo"},
		{name: "malformed native clone url", in: "entire://aws-us-east-2.entire.io/et/acme/widgets/extra", wantErr: "invalid --repo"},
		{name: "web url native", in: "https://entire.com/et/proj/repo", forge: "et", owner: "proj", repo: "repo"},
		{name: "web url mirror", in: "https://entire.com/gh/o/r", forge: "gh", owner: "o", repo: "r"},
		{name: "web url schemeless", in: "entire.com/gh/o/r", forge: "gh", owner: "o", repo: "r"},
		{name: "web url malformed echoes typed", in: "https://entire.com/et/proj/repo/extra", wantErr: `invalid --repo "https://entire.com/et/proj/repo/extra"`},
		{name: "web url credentialed", in: "https://u:secret@entire.com/et/proj/repo", wantErr: "invalid --repo"},
		{name: "entire clone url is not a web url", in: "entire://h/entire.com/et/a/b", wantErr: "invalid --repo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			forge, owner, repo, err := parseExplainRepoFlag(tc.in)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.NotContains(t, err.Error(), "secret", "a credentialed URL must not echo its userinfo")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.forge, forge)
			assert.Equal(t, tc.owner, owner)
			assert.Equal(t, tc.repo, repo)
		})
	}
}

func TestExplainRepoRefIsForgeQualified(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "gh/acme/widgets", explainRepoRef(mirrorCloneForge, "acme", "widgets"))
	assert.Equal(t, "et/acme/widgets", explainRepoRef(nativeCloneForge, "acme", "widgets"))
}

// TestExplainRepoIsCurrent checks same-repo detection against the origin URL.
// Not parallel: uses t.Chdir.
func TestExplainRepoIsCurrent(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	testutil.InstallFakeSSH(t, nil)
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	t.Chdir(dir)

	setOrigin := func(t *testing.T, url string) {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "git", "-C", dir, "remote", "remove", "origin").CombinedOutput()
		if err != nil && !strings.Contains(string(out), "No such remote") {
			t.Logf("remove origin: %s", out)
		}
		out, err = exec.CommandContext(t.Context(), "git", "-C", dir, "remote", "add", "origin", url).CombinedOutput()
		require.NoError(t, err, "add origin: %s", out)
	}

	ctx := context.Background()

	setOrigin(t, "git@github.com:acme/widgets.git")
	assert.True(t, explainRepoIsCurrent(ctx, "gh", "acme", "widgets"))
	assert.True(t, explainRepoIsCurrent(ctx, "GH", "ACME", "Widgets"), "comparison is case-insensitive")
	assert.False(t, explainRepoIsCurrent(ctx, "gh", "acme", "other"))

	setOrigin(t, "https://github.com/acme/widgets")
	assert.True(t, explainRepoIsCurrent(ctx, "gh", "acme", "widgets"))

	// entire:// mirror URLs carry the forge in the path.
	setOrigin(t, "entire://aws-us-east-2.entire.io/gh/acme/widgets")
	assert.True(t, explainRepoIsCurrent(ctx, "gh", "acme", "widgets"))
	assert.False(t, explainRepoIsCurrent(ctx, "et", "acme", "widgets"), "same-named native repo is distinct")

	// Entire-native origins match only the native forge-qualified ref.
	setOrigin(t, "entire://aws-us-east-2.entire.io/et/acme/widgets")
	assert.True(t, explainRepoIsCurrent(ctx, "et", "acme", "widgets"))
	assert.False(t, explainRepoIsCurrent(ctx, "gh", "acme", "widgets"), "same-named GitHub repo is distinct")

	// `.git` is decoration on a native origin too, so it is dropped on the way
	// in and the origin is the repo named "widgets".
	setOrigin(t, "entire://aws-us-east-2.entire.io/et/acme/widgets.git")
	assert.True(t, explainRepoIsCurrent(ctx, "et", "acme", "widgets"))

	// A non-GitHub origin with a coincidentally matching owner/name must not
	// count as the current GitHub repo.
	setOrigin(t, "git@gitlab.com:acme/widgets.git")
	assert.False(t, explainRepoIsCurrent(ctx, "gh", "acme", "widgets"))
}

// --- render paths -----------------------------------------------------

// stubCrossRepoReader serves a fixed checkpoint so the render paths can be
// exercised without a cell.
type stubCrossRepoReader struct {
	transcript   []byte
	noTranscript bool // ReadSessionContent reports ErrNoTranscript, as a store does for a files/prompt-only checkpoint
	metaErr      error
	sessions     int
	resolvedSHA  string
	resolveErr   error
}

func (s *stubCrossRepoReader) Read(context.Context, id.CheckpointID) (*checkpoint.CheckpointSummary, error) {
	n := s.sessions
	if n == 0 {
		n = 1
	}
	return &checkpoint.CheckpointSummary{
		CheckpointID:     testAPICheckpointID,
		Strategy:         "manual-commit",
		CheckpointsCount: 4,
		FilesTouched:     []string{"README.md"},
		Sessions:         make([]checkpoint.SessionFilePaths, n),
		TokenUsage:       &types.TokenUsage{InputTokens: 10, OutputTokens: 20},
	}, nil
}

func (s *stubCrossRepoReader) List(context.Context) ([]checkpoint.CheckpointInfo, error) {
	return nil, errors.New("not supported")
}

func (s *stubCrossRepoReader) ReadSessionMetadata(_ context.Context, cid id.CheckpointID, _ int) (*checkpoint.Metadata, error) {
	if s.metaErr != nil {
		return nil, s.metaErr
	}
	return &checkpoint.Metadata{
		CheckpointID: cid,
		SessionID:    "stub-session",
		Strategy:     "manual-commit",
		CreatedAt:    time.Date(2026, 7, 14, 17, 30, 22, 0, time.UTC),
		Agent:        types.AgentType("Claude Code"),
	}, nil
}

func (s *stubCrossRepoReader) ReadSessionPrompts(context.Context, id.CheckpointID, int) (string, error) {
	return "do the foreign thing", nil
}

func (s *stubCrossRepoReader) ReadSessionMetadataAndPrompts(ctx context.Context, cid id.CheckpointID, idx int) (*checkpoint.Metadata, string, error) {
	meta, err := s.ReadSessionMetadata(ctx, cid, idx)
	if err != nil {
		return nil, "", err
	}
	return meta, "do the foreign thing", nil
}

func (s *stubCrossRepoReader) ReadSessionContent(ctx context.Context, cid id.CheckpointID, idx int) (*checkpoint.SessionContent, error) {
	if s.noTranscript {
		return nil, checkpoint.ErrNoTranscript
	}
	meta, prompts, err := s.ReadSessionMetadataAndPrompts(ctx, cid, idx)
	if err != nil {
		return nil, err
	}
	return &checkpoint.SessionContent{Metadata: *meta, Transcript: s.transcript, Prompts: prompts}, nil
}

// The task tier answers like the real API reader: the cell does not serve
// task records.
func (s *stubCrossRepoReader) ListTasks(ctx context.Context, cid id.CheckpointID) ([]checkpoint.TaskEntry, error) {
	return (&apiCheckpointReader{ownerRepo: "gh/acme/widgets"}).ListTasks(ctx, cid)
}

func (s *stubCrossRepoReader) ReadTaskTranscript(ctx context.Context, cid id.CheckpointID, toolUseID string) ([]byte, error) {
	return (&apiCheckpointReader{ownerRepo: "gh/acme/widgets"}).ReadTaskTranscript(ctx, cid, toolUseID)
}

func (s *stubCrossRepoReader) GetCheckpointAuthor(context.Context, id.CheckpointID) (checkpoint.Author, error) {
	return checkpoint.Author{Name: "Foreign Author"}, nil
}

func (s *stubCrossRepoReader) checkpointCommit(context.Context, id.CheckpointID) ([]associatedCommit, error) {
	return []associatedCommit{{SHA: "13e379e4b", ShortSHA: "13e379e", Message: "foreign commit"}}, nil
}

func (s *stubCrossRepoReader) resolveCommitCheckpoint(_ context.Context, sha string) (id.CheckpointID, error) {
	s.resolvedSHA = sha
	if s.resolveErr != nil {
		return id.EmptyCheckpointID, s.resolveErr
	}
	return testAPICheckpointID, nil
}

// withStubCrossRepoReader points the cross-repo path at stub and records the
// coordinates it was asked to read. It swaps a package-level var, so its
// callers must not use t.Parallel() — concurrent tests would clobber each
// other's stub and read another test's checkpoint.
func withStubCrossRepoReader(t *testing.T, stub crossRepoReader) *string {
	t.Helper()
	var asked string
	prev := newCrossRepoReader
	newCrossRepoReader = func(_ context.Context, _ bool, forge, owner, repo string) (crossRepoReader, error) {
		asked = forge + "/" + owner + "/" + repo
		return stub, nil
	}
	t.Cleanup(func() { newCrossRepoReader = prev })
	return &asked
}

func TestRunCrossRepoExplain_Prose(t *testing.T) {
	stub := &stubCrossRepoReader{transcript: []byte(`{"type":"user","message":{"role":"user","content":"do the foreign thing"}}` + "\n")}
	asked := withStubCrossRepoReader(t, stub)

	var out, errOut bytes.Buffer
	require.NoError(t, runCrossRepoExplain(context.Background(), &out, &errOut, crossRepoExplainOptions{
		repoFlag:     "gh/acme/widgets",
		target:       testAPICheckpointID.String(),
		sessionIndex: -1,
		verbose:      true,
		noPager:      true,
	}))

	assert.Equal(t, "gh/acme/widgets", *asked)
	got := out.String()
	assert.Contains(t, got, testAPICheckpointID.String())
	assert.Contains(t, got, "Foreign Author", "the cell's author must render without a local commit")
	assert.Contains(t, got, "13e379e", "the checkpoint's own commit must render, not '(none on this branch)'")
	assert.NotContains(t, got, "none on this branch")
	assert.Contains(t, got, "do the foreign thing")
}

// A checkpoint without a transcript is explained from its metadata and
// prompts, for the latest session and for an explicit one.
func TestRunCrossRepoExplain_CheckpointWithoutTranscript(t *testing.T) {
	for _, index := range []int{-1, 0} {
		t.Run(fmt.Sprintf("session index %d", index), func(t *testing.T) {
			withStubCrossRepoReader(t, &stubCrossRepoReader{noTranscript: true})

			var out, errOut bytes.Buffer
			require.NoError(t, runCrossRepoExplain(context.Background(), &out, &errOut, crossRepoExplainOptions{
				repoFlag:     "gh/acme/widgets",
				target:       testAPICheckpointID.String(),
				sessionIndex: index,
				verbose:      true,
				noPager:      true,
			}))
			assert.Contains(t, out.String(), testAPICheckpointID.String())
			assert.Contains(t, out.String(), "do the foreign thing")
		})
	}
}

func TestRunCrossRepoExplain_JSON(t *testing.T) {
	asked := withStubCrossRepoReader(t, &stubCrossRepoReader{sessions: 2})

	var out, errOut bytes.Buffer
	require.NoError(t, runCrossRepoExplain(context.Background(), &out, &errOut, crossRepoExplainOptions{
		repoFlag:     "gh/acme/widgets",
		target:       testAPICheckpointID.String(),
		sessionIndex: -1,
		json:         true,
	}))
	assert.Equal(t, "gh/acme/widgets", *asked)

	var envelope struct {
		CheckpointID string `json:"checkpoint_id"`
		SessionCount int    `json:"session_count"`
		Partial      bool   `json:"partial"`
	}
	require.NoError(t, json.Unmarshal(out.Bytes(), &envelope), "stdout must be clean JSON")
	assert.Equal(t, testAPICheckpointID.String(), envelope.CheckpointID)
	assert.Equal(t, 2, envelope.SessionCount)
	assert.False(t, envelope.Partial, "a complete read must not be flagged partial")

	// The API does not serve subagent task records: the key is omitted rather
	// than reported as an empty list, and that is not a partial export.
	var raw map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &raw))
	assert.NotContains(t, raw, "tasks")
	assert.NotContains(t, raw, "tasks_error")
}

func TestRunCrossRepoExplain_TaskTranscriptIsUnsupported(t *testing.T) {
	withStubCrossRepoReader(t, &stubCrossRepoReader{})

	var out, errOut bytes.Buffer
	err := runCrossRepoExplain(context.Background(), &out, &errOut, crossRepoExplainOptions{
		repoFlag:     "gh/acme/widgets",
		target:       testAPICheckpointID.String(),
		sessionIndex: -1,
		transcript:   true,
		task:         "toolu_x",
	})
	require.ErrorIs(t, err, checkpoint.ErrTaskRecordsUnsupported)
	assert.Contains(t, err.Error(), "gh/acme/widgets")
	assert.Empty(t, out.String())
}

func TestRunCrossRepoExplain_NativeRepoThreadsForge(t *testing.T) {
	asked := withStubCrossRepoReader(t, &stubCrossRepoReader{sessions: 1})

	var out, errOut bytes.Buffer
	require.NoError(t, runCrossRepoExplain(context.Background(), &out, &errOut, crossRepoExplainOptions{
		repoFlag:     "entire://aws-us-east-2.entire.io/et/acme/widgets",
		target:       testAPICheckpointID.String(),
		sessionIndex: -1,
		json:         true,
	}))
	assert.Equal(t, "et/acme/widgets", *asked)
}

// A session whose metadata can't be read must produce the same partial-export
// contract as the local path: envelope on stdout, diagnostic on stderr, non-nil
// error so automation can't mistake it for a clean export.
func TestRunCrossRepoExplain_JSONPartialFailsHard(t *testing.T) {
	withStubCrossRepoReader(t, &stubCrossRepoReader{metaErr: errors.New("boom")})

	var out, errOut bytes.Buffer
	err := runCrossRepoExplain(context.Background(), &out, &errOut, crossRepoExplainOptions{
		repoFlag:     "gh/acme/widgets",
		target:       testAPICheckpointID.String(),
		sessionIndex: -1,
		json:         true,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "export incomplete")
	assert.Contains(t, errOut.String(), "failed to read metadata")

	var envelope map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &envelope), "the envelope is still written to stdout")
	assert.Equal(t, true, envelope["partial"])
}

func TestRunCrossRepoExplain_TranscriptWritesBytesVerbatim(t *testing.T) {
	raw := []byte(`{"type":"user"}` + "\n" + `{"type":"assistant"}` + "\n")
	withStubCrossRepoReader(t, &stubCrossRepoReader{transcript: raw})

	var out, errOut bytes.Buffer
	require.NoError(t, runCrossRepoExplain(context.Background(), &out, &errOut, crossRepoExplainOptions{
		repoFlag:      "gh/acme/widgets",
		target:        testAPICheckpointID.String(),
		sessionIndex:  -1,
		rawTranscript: true,
	}))
	assert.Equal(t, string(raw), out.String(), "transcript bytes must pass through unmodified")
}

func TestRunCrossRepoExplain_EmptyTranscriptIsAnError(t *testing.T) {
	withStubCrossRepoReader(t, &stubCrossRepoReader{})

	var out, errOut bytes.Buffer
	err := runCrossRepoExplain(context.Background(), &out, &errOut, crossRepoExplainOptions{
		repoFlag:     "gh/acme/widgets",
		target:       testAPICheckpointID.String(),
		sessionIndex: -1,
		transcript:   true,
	})
	require.ErrorContains(t, err, "has no transcript")
	// Copilot (PR #1942): a failure must not be preceded by a success marker.
	assert.NotContains(t, errOut.String(), "✓", "an empty transcript must not report success first")
}

func TestRunCrossRepoExplain_RejectsPrefix(t *testing.T) {
	for name, target := range map[string]string{
		"ulid prefix":       "01KXGT",
		"short commit hash": "13e379e",
		"39-hex":            strings.Repeat("a", 39),
	} {
		t.Run(name, func(t *testing.T) {
			stub := &stubCrossRepoReader{}
			withStubCrossRepoReader(t, stub)

			err := runCrossRepoExplain(context.Background(), io.Discard, io.Discard, crossRepoExplainOptions{
				repoFlag:     "gh/acme/widgets",
				target:       target,
				sessionIndex: -1,
			})
			require.ErrorContains(t, err, "requires a full checkpoint ID")
			// The message has to name the other accepted form, or an agent that
			// pasted a short SHA from a search hit learns only half the rule.
			assert.Contains(t, err.Error(), "commit SHA")
			assert.Empty(t, stub.resolvedSHA, "a non-SHA target must never reach the cell as a commit")
		})
	}
}

// ENT-2102: a search hit's commit SHA is what agents paste into explain --repo.
func TestRunCrossRepoExplain_CommitSHAResolvesToCheckpoint(t *testing.T) {
	stub := &stubCrossRepoReader{transcript: []byte(`{"type":"user","message":{"role":"user","content":"do the foreign thing"}}` + "\n")}
	asked := withStubCrossRepoReader(t, stub)

	sha := "13E379E4B0000000000000000000000000000000"
	var out bytes.Buffer
	require.NoError(t, runCrossRepoExplain(context.Background(), &out, io.Discard, crossRepoExplainOptions{
		repoFlag:     "gh/acme/widgets",
		target:       sha,
		sessionIndex: -1,
		noPager:      true,
		verbose:      true,
	}))
	assert.Equal(t, "gh/acme/widgets", *asked)
	assert.Equal(t, sha, stub.resolvedSHA, "the SHA reaches the reader as given; the reader owns normalization")
	assert.Contains(t, out.String(), testAPICheckpointID.String(), "the resolved checkpoint is what gets rendered")
	assert.Contains(t, out.String(), "do the foreign thing")
}

func TestRunCrossRepoExplain_CommitFlagResolvesToCheckpoint(t *testing.T) {
	stub := &stubCrossRepoReader{}
	withStubCrossRepoReader(t, stub)

	sha := "13e379e4b0000000000000000000000000000000"
	var out bytes.Buffer
	require.NoError(t, runCrossRepoExplain(context.Background(), &out, io.Discard, crossRepoExplainOptions{
		repoFlag:     "gh/acme/widgets",
		commitSHA:    sha,
		sessionIndex: -1,
		noPager:      true,
	}))
	assert.Equal(t, sha, stub.resolvedSHA)
	assert.Contains(t, out.String(), testAPICheckpointID.String())
}

// The flag layer rejects the pair first; this pins the classifier's own
// refusal so a new caller cannot reach the reader with two targets.
func TestClassifyCrossRepoTarget_RejectsTwoTargets(t *testing.T) {
	t.Parallel()

	_, _, err := classifyCrossRepoTarget(crossRepoExplainOptions{
		commitSHA:    strings.Repeat("a", 40),
		checkpointID: testAPICheckpointID.String(),
	})
	require.ErrorContains(t, err, "cannot combine --commit with --checkpoint")
}

func TestRunCrossRepoExplain_CommitSHAResolutionErrorSurfaces(t *testing.T) {
	stub := &stubCrossRepoReader{resolveErr: errors.New("commit 13e379e in gh/acme/widgets has no linked Entire checkpoint")}
	withStubCrossRepoReader(t, stub)

	var errOut bytes.Buffer
	err := runCrossRepoExplain(context.Background(), io.Discard, &errOut, crossRepoExplainOptions{
		repoFlag:     "gh/acme/widgets",
		target:       "13e379e4b0000000000000000000000000000000",
		sessionIndex: -1,
	})
	require.ErrorContains(t, err, "no linked Entire checkpoint")
	assert.NotContains(t, errOut.String(), "✓", "a failed resolution must not report success first")
}

func TestCrossRepoExplainSessionIndex(t *testing.T) {
	t.Parallel()

	assert.Equal(t, -1, crossRepoExplainSessionIndex(false, 0), "unset means latest session")
	assert.Equal(t, 0, crossRepoExplainSessionIndex(true, 0))
	assert.Equal(t, 3, crossRepoExplainSessionIndex(true, 3))
}

// --- flag layer -------------------------------------------------------

func TestExplainCmd_RepoFlagValidation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "repo without a checkpoint",
			args:    []string{"checkpoint", "explain", "--repo", "gh/acme/widgets"},
			wantErr: "--repo requires a checkpoint ID",
		},
		{
			name:    "repo without a forge",
			args:    []string{"checkpoint", "explain", testAPICheckpointID.String(), "--repo", "acme/widgets"},
			wantErr: "forge prefix is required",
		},
		{
			name:    "repo with a commit ref instead of a full SHA",
			args:    []string{"checkpoint", "explain", "--repo", "gh/acme/widgets", "--commit", "HEAD"},
			wantErr: "--commit with --repo requires a full commit SHA",
		},
		{
			// Codex adversarial review: without this the classifier picked the
			// SHA and silently explained a different checkpoint than --checkpoint named.
			name:    "repo with both --commit and --checkpoint",
			args:    []string{"checkpoint", "explain", "--repo", "gh/acme/widgets", "--commit", strings.Repeat("a", 40), "--checkpoint", testAPICheckpointID.String()},
			wantErr: "[commit checkpoint]",
		},
		{
			name:    "repo with both targets under --json",
			args:    []string{"checkpoint", "explain", "--repo", "gh/acme/widgets", "--commit", strings.Repeat("a", 40), "--checkpoint", testAPICheckpointID.String(), "--json"},
			wantErr: "[commit checkpoint]",
		},
		{
			name:    "repo with both targets under --transcript",
			args:    []string{"checkpoint", "explain", "--repo", "gh/acme/widgets", "--commit", strings.Repeat("a", 40), "--checkpoint", testAPICheckpointID.String(), "--transcript"},
			wantErr: "[commit checkpoint]",
		},
		{
			name:    "repo with a SHA under --checkpoint",
			args:    []string{"checkpoint", "explain", "--repo", "gh/acme/widgets", "--checkpoint", strings.Repeat("a", 40)},
			wantErr: "--checkpoint with --repo requires a full checkpoint ID",
		},
		{
			name:    "repo with generate",
			args:    []string{"checkpoint", "explain", "abc", "--repo", "gh/acme/widgets", "--generate"},
			wantErr: "[repo generate]",
		},
		{
			name:    "repo with session filter",
			args:    []string{"checkpoint", "explain", "abc", "--repo", "gh/acme/widgets", "--session", "s1"},
			wantErr: "[repo session]",
		},
		{
			name:    "repo with search-all",
			args:    []string{"checkpoint", "explain", "abc", "--repo", "gh/acme/widgets", "--search-all"},
			wantErr: "[repo search-all]",
		},
		{
			name:    "insecure without repo",
			args:    []string{"checkpoint", "explain", "abc", "--insecure-http-auth"},
			wantErr: "--insecure-http-auth only applies with --repo",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := NewRootCmd()
			root.SetArgs(tc.args)
			root.SetOut(io.Discard)
			root.SetErr(io.Discard)
			err := root.ExecuteContext(explainEnabledContext(t))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestExplainCmd_RepoFlagHelpIncludesNativeForms(t *testing.T) {
	t.Parallel()

	cmd := newExplainCmd()
	repoFlag := cmd.Flags().Lookup("repo")
	require.NotNil(t, repoFlag)
	assert.Contains(t, repoFlag.Usage, "et/project/repo")
	assert.Contains(t, repoFlag.Usage, "gh/owner/name")
	assert.Contains(t, repoFlag.Usage, "entire://<host>/gh/<owner>/<repo>")
	assert.Contains(t, repoFlag.Usage, "entire://<host>/et/<project>/<repo>")
	assert.Contains(t, cmd.Long, "--repo et/project/repo")
	assert.Contains(t, cmd.Long, "--repo gh/owner/name")
}

// Bugbot (PR #1942): the default no-summary hint tells the reader to run
// `explain --generate`, which is rejected with --repo and impossible against a
// read-only reader. A foreign checkpoint must say why instead of naming a
// command that cannot succeed.
func TestRunCrossRepoExplain_NoDeadGenerateHint(t *testing.T) {
	withStubCrossRepoReader(t, &stubCrossRepoReader{
		transcript: []byte(`{"type":"user","message":{"role":"user","content":"do the foreign thing"}}` + "\n"),
	})

	var out, errOut bytes.Buffer
	require.NoError(t, runCrossRepoExplain(context.Background(), &out, &errOut, crossRepoExplainOptions{
		repoFlag:     "gh/acme/widgets",
		target:       testAPICheckpointID.String(),
		sessionIndex: -1,
		verbose:      true,
		noPager:      true,
	}))

	got := out.String()
	assert.NotContains(t, got, "--generate", "must not advertise a flag that --repo rejects")
	assert.Contains(t, got, "repo that owns it (gh/acme/widgets)")
}

// The local path keeps its hint: the fix must be scoped to cross-repo reads.
func TestFormatCheckpointOutput_LocalKeepsGenerateHint(t *testing.T) {
	t.Parallel()

	summary := &checkpoint.CheckpointSummary{CheckpointID: testAPICheckpointID}
	content := &checkpoint.SessionContent{
		Metadata: checkpoint.Metadata{CheckpointID: testAPICheckpointID, SessionID: "s"},
		Prompts:  "do the local thing",
	}
	got := formatCheckpointOutput(context.Background(), summary, content, testAPICheckpointID, nil, checkpoint.Author{}, true, false, &bytes.Buffer{})
	assert.Contains(t, got, "--generate", "the local hint is still actionable")
}

func TestCrossRepoReadSource(t *testing.T) {
	t.Parallel()

	_, ok := crossRepoReadSource(context.Background())
	assert.False(t, ok, "an unmarked context is a local read")

	src, ok := crossRepoReadSource(withCrossRepoRead(context.Background(), "gh/acme/widgets"))
	assert.True(t, ok)
	assert.Equal(t, "gh/acme/widgets", src)

	_, ok = crossRepoReadSource(withCrossRepoRead(context.Background(), ""))
	assert.False(t, ok, "an empty repo name must not count as a cross-repo read")
}
