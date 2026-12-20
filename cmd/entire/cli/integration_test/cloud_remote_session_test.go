//go:build integration

package integration

import (
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/cloudsession"
	"github.com/entireio/cli/cmd/entire/cli/paths"
)

// TestCloudSession_RecordsRemoteSessionOnCheckpoint runs a Claude Code
// session with the Claude Code cloud env on its hooks and checks the
// condensed session metadata: provider, session ID and owner kind are
// recorded, and neither the email nor the account or organization UUID in
// the same env reaches any checkpoint metadata file.
func TestCloudSession_RecordsRemoteSessionOnCheckpoint(t *testing.T) {
	t.Parallel()

	const (
		remoteID    = "cse_01ABCdef234567"
		email       = "cloud-person@example.com"
		accountUUID = "11111111-2222-4333-8444-555555555555"
		orgUUID     = "66666666-7777-4888-8999-aaaaaaaaaaaa"
	)

	env := NewFeatureBranchEnv(t)
	enableReviewAgent(t, env, agentClaudeCode)
	sess := env.NewSession()

	cloudEnv := []string{
		cloudsession.EnvRemote + "=true",
		cloudsession.EnvRemoteSessionID + "=" + remoteID,
		cloudsession.EnvSessionID + "=" + sess.ID,
		cloudsession.EnvSessionOwner + `={"owner":"account","account":true,"bot":false,"org_service":false}`,
		"CLAUDE_CODE_USER_EMAIL=" + email,
		"CLAUDE_CODE_ACCOUNT_UUID=" + accountUUID,
		"CLAUDE_CODE_ORGANIZATION_UUID=" + orgUUID,
	}
	if err := env.SimulateUserPromptSubmitWithReviewEnvVars(sess.ID, "add a file", cloudEnv); err != nil {
		t.Fatalf("SimulateUserPromptSubmit: %v", err)
	}

	env.WriteFile("cloud.go", "package main\n")
	sess.CreateTranscript("add a file", []FileChange{{Path: "cloud.go", Content: "package main\n"}})
	if err := env.SimulateStop(sess.ID, sess.TranscriptPath); err != nil {
		t.Fatalf("SimulateStop: %v", err)
	}
	env.GitCommitWithHooks("add cloud file", "cloud.go")

	checkpointID := env.GetCheckpointIDFromCommitMessage(env.GetHeadHash())
	if checkpointID == "" {
		t.Fatal("expected Entire-Checkpoint trailer on HEAD")
	}

	metadata := readSessionMetadata(t, env, checkpointID)
	rs := metadata.RemoteSession
	if rs == nil {
		t.Fatal("session metadata has no remote_session")
	}
	if rs.Provider != cloudsession.ProviderClaudeCodeCloud || rs.SessionID != remoteID || rs.OwnerKind != cloudsession.OwnerAccount {
		t.Fatalf("remote_session = %+v", *rs)
	}

	for _, path := range []string{SessionMetadataPath(checkpointID), CheckpointSummaryPath(checkpointID)} {
		content, found := env.ReadFileFromBranch(paths.MetadataBranchName, path)
		if !found {
			t.Fatalf("%s not found", path)
		}
		for _, secret := range []string{email, accountUUID, orgUUID} {
			if strings.Contains(content, secret) {
				t.Errorf("%s contains %q:\n%s", path, secret, content)
			}
		}
	}
}
