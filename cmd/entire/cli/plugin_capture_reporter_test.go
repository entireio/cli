package cli

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
)

// fakeUserHookInstaller is a UserHookInstaller whose user-level report says
// its capture moved to a plugin, without agent.PluginCaptureReporter. It
// records the context InspectUserHooks was called with.
type fakeUserHookInstaller struct {
	agent.Agent

	state       agent.UserHookState
	inspectedIn context.Context
}

func (f *fakeUserHookInstaller) Name() types.AgentName { return "fake-plugin-agent" }
func (f *fakeUserHookInstaller) Type() types.AgentType { return "Fake Agent" }

func (f *fakeUserHookInstaller) EnsureUserHooks(context.Context, func(context.Context) bool) (agent.UserHookInstall, error) {
	return agent.UserHookInstall{}, nil
}

func (f *fakeUserHookInstaller) RemoveUserHooks(context.Context) (bool, string, error) {
	return false, "", nil
}

func (f *fakeUserHookInstaller) InspectUserHooks(ctx context.Context) agent.UserHookReport {
	f.inspectedIn = ctx //nolint:fatcontext // the test reads back which context the caller passed
	return agent.UserHookReport{State: f.state}
}

func (f *fakeUserHookInstaller) HookSessionID([]byte) string                { return "" }
func (f *fakeUserHookInstaller) ProjectHooksSupersede(context.Context) bool { return false }

// fakePluginCaptureInstaller is fakeUserHookInstaller with plugin capture.
type fakePluginCaptureInstaller struct {
	fakeUserHookInstaller

	viaPlugin bool
	capture   agent.PluginCaptureState
}

func (f *fakePluginCaptureInstaller) CapturesThroughPlugin() bool { return f.viaPlugin }

func (f *fakePluginCaptureInstaller) PluginCaptureStatus(context.Context, bool) agent.PluginCaptureState {
	return f.capture
}

func (f *fakePluginCaptureInstaller) RecordPluginRun(context.Context) error { return nil }

func (f *fakePluginCaptureInstaller) ProjectHooksComplete(context.Context) bool { return false }

// Only an agent with agent.PluginCaptureReporter has plugin capture: one
// without it is never reported as recorded through a plugin, whatever its
// user-level report says, and never labeled or flagged as such.
func TestPluginCapture_OnlyThroughReporter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	current := agent.UserHookReport{State: agent.UserHooksCurrent}

	t.Run("without_reporter", func(t *testing.T) {
		t.Parallel()
		installer := &fakeUserHookInstaller{state: agent.UserHooksViaPlugin}
		_, ok := pluginCaptureState(ctx, installer, true)
		assert.False(t, ok, "an agent without plugin capture has no plugin state to report")
		assert.False(t, userHooksBesidePlugin(installer, current))
		assert.Equal(t, "Fake Agent", globalEnableAgentLabel(ctx, installer))

		var out bytes.Buffer
		reportUserHooksViaPlugin(ctx, &out, installer)
		assert.NotContains(t, out.String(), "Warning")
	})

	t.Run("with_reporter", func(t *testing.T) {
		t.Parallel()
		installer := &fakePluginCaptureInstaller{
			fakeUserHookInstaller: fakeUserHookInstaller{state: agent.UserHooksViaPlugin},
			viaPlugin:             true,
			capture:               agent.PluginCaptureOffForUser,
		}
		state, ok := pluginCaptureState(ctx, installer, true)
		require.True(t, ok)
		assert.Equal(t, agent.PluginCaptureOffForUser, state)
		assert.True(t, userHooksBesidePlugin(installer, current))
		assert.Equal(t, "Fake Agent (through the Entire plugin)", globalEnableAgentLabel(ctx, installer))

		var out bytes.Buffer
		reportUserHooksViaPlugin(ctx, &out, installer)
		assert.Contains(t, out.String(), "Warning: "+claudePluginNotUserEnabled)
	})

	t.Run("reporter_not_capturing_through_plugin", func(t *testing.T) {
		t.Parallel()
		installer := &fakePluginCaptureInstaller{fakeUserHookInstaller: fakeUserHookInstaller{state: agent.UserHooksCurrent}}
		assert.False(t, userHooksBesidePlugin(installer, current))
		assert.Equal(t, "Fake Agent", globalEnableAgentLabel(ctx, installer))
	})
}

// --claude-capture=hooks fails the command only for the agent with plugin
// capture whose hooks were not added; other agents' installs stay
// best-effort.
func TestClaudeCaptureChange_ReportInstallOnlyForPluginCapture(t *testing.T) {
	t.Parallel()
	failed := userHookInstallResult{err: errors.New("disk full")}

	t.Run("without_reporter", func(t *testing.T) {
		t.Parallel()
		change := claudeCaptureChange{wantHooks: true}
		var out, errOut bytes.Buffer
		change.reportInstall(&out, &errOut, &fakeUserHookInstaller{}, failed)
		require.NoError(t, change.exitErr())
		assert.Empty(t, out.String())
		assert.Empty(t, errOut.String())
	})

	t.Run("with_reporter", func(t *testing.T) {
		t.Parallel()
		change := claudeCaptureChange{wantHooks: true}
		var out, errOut bytes.Buffer
		change.reportInstall(&out, &errOut, &fakePluginCaptureInstaller{}, failed)
		require.Error(t, change.exitErr())
		assert.Contains(t, errOut.String(), "Fake Agent's user-level hooks were not added")
	})

	t.Run("with_reporter_not_in_use", func(t *testing.T) {
		t.Parallel()
		change := claudeCaptureChange{wantHooks: true}
		var out, errOut bytes.Buffer
		notInUse := userHookInstallResult{err: agent.ErrUserHooksNotInUse}
		change.reportInstall(&out, &errOut, &fakePluginCaptureInstaller{}, notInUse)
		require.NoError(t, change.exitErr())
		assert.Empty(t, errOut.String())
	})
}

type labelCtxKey struct{}

// globalEnableAgentLabel inspects the user-level hooks with the command's
// context, not a fresh one, so the command's cancellation and values reach
// the agent.
func TestGlobalEnableAgentLabel_UsesCommandContext(t *testing.T) {
	t.Parallel()
	ctx := context.WithValue(context.Background(), labelCtxKey{}, "command")
	installer := &fakePluginCaptureInstaller{fakeUserHookInstaller: fakeUserHookInstaller{state: agent.UserHooksViaPlugin}}
	globalEnableAgentLabel(ctx, installer)
	require.NotNil(t, installer.inspectedIn)
	assert.Equal(t, "command", installer.inspectedIn.Value(labelCtxKey{}))
}
