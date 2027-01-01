package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/grokbot"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/stringutil"
)

const enableGrokBotCommand = "entire enable --agent grokbot"

// checkGrokBotEnable refuses to turn on Grok Bot recording where it can't work,
// or when the Bot asks for it: the chats are the user's, so the choice is too.
func checkGrokBotEnable() error {
	if !grokbot.Supported() {
		return errors.New("recording Grok Bot works only on a Mac")
	}
	if agent.InGrokBot() {
		return fmt.Errorf("only the user can turn on Grok Bot recording; ask them to run this in their own terminal: %s", enableGrokBotCommand)
	}
	return nil
}

func enableGrokBotRecording(ctx context.Context) error {
	if err := settings.SetRecordGrokBot(ctx, true); err != nil {
		return fmt.Errorf("failed to turn on Grok Bot recording: %w", err)
	}
	if on, err := grokBotRecordingOn(ctx); err != nil || !on {
		return errors.Join(fmt.Errorf("could not turn on Grok Bot recording: %s must be your own file, not tracked by git", settings.EntireSettingsLocalFile), err)
	}
	return nil
}

func printGrokBotEnabled(w io.Writer) {
	fmt.Fprintln(w, "  Grok Bot will link its commits here to the chat messages behind them.")
	fmt.Fprintln(w, "  Saved: the request, earlier requests that name this folder, and the Bot's replies.")
	fmt.Fprintln(w, "  A reply can mention other things from the same chat. The Bot needs the Entire plugin.")
	fmt.Fprintln(w, "  To stop: entire agent remove grokbot")
}

func removeGrokBot(ctx context.Context, w io.Writer) error {
	on, err := grokBotRecordingOn(ctx)
	if err != nil {
		return err
	}
	if err := settings.SetRecordGrokBot(ctx, false); err != nil {
		return fmt.Errorf("failed to turn off Grok Bot recording: %w", err)
	}
	if on {
		fmt.Fprintln(w, "Grok Bot recording is off in this repository.")
	} else {
		fmt.Fprintln(w, "Grok Bot recording was not on in this repository.")
	}
	return nil
}

func grokBotRecordingOn(ctx context.Context) (bool, error) {
	s, err := settings.Load(ctx)
	if err != nil {
		return false, fmt.Errorf("load settings: %w", err)
	}
	return s.RecordGrokBot, nil
}

// withGrokBot adds Grok Bot, which has no hooks to find, to the agents listed
// for this repository when recording it is on.
func withGrokBot(ctx context.Context, scopes agentHookScopes) agentHookScopes {
	if on, err := grokBotRecordingOn(ctx); err == nil && on {
		scopes.project = append(slices.Clone(scopes.project), agent.AgentNameGrokBot)
	}
	return scopes
}

// attachOff reports, and tells the caller, that Entire is disabled here or that
// recording Grok Bot is.
// Not an error: the Bot runs attach after every commit, in every repository.
func attachOff(ctx context.Context, w io.Writer, agentName string) (bool, error) {
	if checkDisabledGuard(ctx, w) {
		return true, nil
	}
	if agentName != string(agent.AgentNameGrokBot) {
		return false, nil
	}
	on, err := grokBotRecordingOn(ctx)
	if err != nil || on {
		return false, err
	}
	fmt.Fprintln(w, "Grok Bot recording is off in this repository, so nothing was recorded.")
	fmt.Fprintf(w, "Only the user can turn it on, in their own terminal: %s\n", enableGrokBotCommand)
	return true, nil
}

// printSavedRequests lists what an excerpt attach saved, since it leaves out
// the rest of the session.
func printSavedRequests(w io.Writer, requests []string) {
	if len(requests) == 0 {
		return
	}
	fmt.Fprintln(w, "  Saved these requests and their replies so far; the rest of the chat was left out:")
	for _, r := range requests {
		fmt.Fprintf(w, "    - %s\n", stringutil.TruncateRunes(strings.Join(strings.Fields(r), " "), 80, "..."))
	}
}
