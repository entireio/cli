package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/settings"
)

const (
	captureModeHooks = "hooks"
	flagGlobalYes    = "yes"
)

func pluginPolicies() []agent.PluginHookPolicy {
	var policies []agent.PluginHookPolicy
	for _, installer := range userHookInstallers() {
		if policy, ok := agent.AsPluginHookPolicy(installer); ok {
			policies = append(policies, policy)
		}
	}
	return policies
}

func captureFlag(policy agent.PluginHookPolicy) string { return string(policy.Name()) + "-capture" }

func globalEnableFlags() []string {
	flags := []string{flagGlobalYes, flagRecordOrg, flagRecordAll, flagCheckpointBackend}
	for _, p := range pluginPolicies() {
		flags = append(flags, captureFlag(p))
	}
	return flags
}

func captureChoices(cmd *cobra.Command) (map[string]string, error) {
	choices := make(map[string]string)
	for _, policy := range pluginPolicies() {
		flag := captureFlag(policy)
		if !cmd.Flags().Changed(flag) {
			continue
		}
		mode, err := cmd.Flags().GetString(flag)
		if err != nil || (mode != captureModeHooks && mode != "plugin") {
			return nil, fmt.Errorf("--%s must be plugin or hooks", flag)
		}
		choices[string(policy.Name())] = mode
	}
	return choices, nil
}

func installGlobalCapture(cmd *cobra.Command, binary string, choices map[string]string) error {
	ctx := cmd.Context()
	var captureErr error
	for _, p := range pluginPolicies() {
		if mode := choices[string(p.Name())]; mode != "" {
			captureErr = errors.Join(captureErr, p.SwitchCapture(ctx, mode))
		}
	}
	installUserHooks(ctx, userHooksStillWanted(binary), func(installer agent.UserHookInstaller, result userHookInstallResult) {
		reportUserHookInstall(cmd, installer, result)
		if choices[string(installer.Name())] == captureModeHooks && result.err != nil {
			captureErr = errors.Join(captureErr, fmt.Errorf("restore %s hooks: %w", installer.Type(), result.err))
		}
	})
	return captureErr
}

func pluginReport(ctx context.Context, installer agent.UserHookInstaller, project bool) agent.PluginCaptureHealth {
	policy, ok := agent.AsPluginHookPolicy(installer)
	if !ok {
		return agent.PluginCaptureHealth{}
	}
	health := policy.PluginCaptureReport(ctx, project)
	if project && health.OwnsCapture && !pluginHookEligible(ctx, policy) {
		return agent.PluginCaptureHealth{Message: fmt.Sprintf("%s plugin selected. Capture is not eligible in this checkout.", policy.Type())}
	}
	return health
}

func pluginCaptureReport(ctx context.Context, project bool) string {
	message, _ := pluginCaptureStatus(ctx, project)
	return message
}

func pluginCaptureStatus(ctx context.Context, project bool) (string, []string) {
	if !settings.UserTierEnablesEverywhere(ctx) {
		return "", nil
	}
	var reports, recentAgents []string
	for _, p := range pluginPolicies() {
		report := pluginReport(ctx, p, project)
		if report.Recent {
			recentAgents = append(recentAgents, string(p.Type()))
		}
		if report.Message != "" {
			reports = append(reports, report.Message)
		}
	}
	return strings.Join(reports, "\n"), recentAgents
}

func registerCaptureFlags(cmd *cobra.Command) {
	for _, policy := range pluginPolicies() {
		cmd.Flags().String(captureFlag(policy), "", fmt.Sprintf("With --global, select plugin or hooks for this %s profile. Review plugin hooks first.", policy.Type()))
	}
}
