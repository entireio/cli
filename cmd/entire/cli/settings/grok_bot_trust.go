package settings

import (
	"context"
	"encoding/json"
)

// recordGrokBotKey is the settings key that turns on Grok Bot recording.
const recordGrokBotKey = "record_grok_bot"

// enforceRecordGrokBotTrust drops record_grok_bot unless it came from a local
// file verified as this developer's own.
//
// It is one person's consent to save parts of their private chats with the
// repository and to skip attach's confirmation, so a committed value must not
// give it for everyone who pulls. An unverifiable repository fails closed.
func enforceRecordGrokBotTrust(ctx context.Context, s *EntireSettings, localSettingsPath string, localData []byte) {
	if s == nil || !s.RecordGrokBot {
		return
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(localData, &raw) != nil || !rawHasValue(raw, recordGrokBotKey) ||
		classifyLocalSettingsDeep(ctx, localSettingsPath) != localOwn {
		s.RecordGrokBot = false
	}
}

// SetRecordGrokBot saves the choice in the local settings file.
func SetRecordGrokBot(ctx context.Context, on bool) error {
	path, raw, _, err := LoadLocalRaw(ctx)
	if err != nil {
		return err
	}
	if on {
		raw[recordGrokBotKey] = json.RawMessage("true")
	} else {
		delete(raw, recordGrokBotKey)
	}
	return SaveLocalRaw(ctx, path, raw)
}
