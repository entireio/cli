package agent

import (
	"context"
	"encoding/json"
	"io"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent/types"
)

// --- Mock types for testing ---

// mockBaseAgent implements only agent.Agent (no optional interfaces).
type mockBaseAgent struct{}

func (m *mockBaseAgent) Name() types.AgentName                        { return "mock" }
func (m *mockBaseAgent) Type() types.AgentType                        { return "Mock" }
func (m *mockBaseAgent) Description() string                          { return "mock agent" }
func (m *mockBaseAgent) DetectPresence(context.Context) (bool, error) { return false, nil }
func (m *mockBaseAgent) ProtectedDirs() []string                      { return nil }
func (m *mockBaseAgent) ReadTranscript(string) ([]byte, error)        { return nil, nil }
func (m *mockBaseAgent) ChunkTranscript(context.Context, []byte, int) ([][]byte, error) {
	return nil, nil
}
func (m *mockBaseAgent) ReassembleTranscript([][]byte) ([]byte, error)     { return nil, nil }
func (m *mockBaseAgent) GetSessionID(*HookInput) string                    { return "" }
func (m *mockBaseAgent) GetSessionDir(string) (string, error)              { return "", nil }
func (m *mockBaseAgent) ResolveSessionFile(string, string) string          { return "" }
func (m *mockBaseAgent) ReadSession(*HookInput) (*AgentSession, error)     { return nil, nil } //nolint:nilnil // test mock
func (m *mockBaseAgent) WriteSession(context.Context, *AgentSession) error { return nil }
func (m *mockBaseAgent) FormatResumeCommand(string) string                 { return "" }

// mockBuiltinHookAgent is a built-in agent that implements HookSupport but NOT CapabilityDeclarer.
type mockBuiltinHookAgent struct {
	mockBaseAgent
}

func (m *mockBuiltinHookAgent) HookNames() []string { return nil }
func (m *mockBuiltinHookAgent) ParseHookEvent(context.Context, string, io.Reader) (*Event, error) {
	return nil, nil //nolint:nilnil // test mock
}
func (m *mockBuiltinHookAgent) InstallHooks(context.Context, bool) (int, error) {
	return 0, nil
}
func (m *mockBuiltinHookAgent) UninstallHooks(context.Context) error            { return nil }
func (m *mockBuiltinHookAgent) AreHooksInstalled(context.Context) (bool, error) { return false, nil }

// mockFullAgent implements all optional interfaces AND CapabilityDeclarer.
type mockFullAgent struct {
	mockBaseAgent

	caps DeclaredCaps
}

func (m *mockFullAgent) DeclaredCapabilities() DeclaredCaps { return m.caps }

// HookSupport
func (m *mockFullAgent) HookNames() []string { return nil }
func (m *mockFullAgent) ParseHookEvent(context.Context, string, io.Reader) (*Event, error) {
	return nil, nil //nolint:nilnil // test mock
}
func (m *mockFullAgent) InstallHooks(context.Context, bool) (int, error) { return 0, nil }
func (m *mockFullAgent) UninstallHooks(context.Context) error            { return nil }
func (m *mockFullAgent) AreHooksInstalled(context.Context) (bool, error) { return false, nil }

// TranscriptAnalyzer
func (m *mockFullAgent) GetTranscriptPosition(string) (int, error) { return 0, nil }
func (m *mockFullAgent) ExtractModifiedFilesFromOffset(context.Context, string, int) ([]string, int, error) {
	return nil, 0, nil
}
func (m *mockFullAgent) ExtractPrompts(string, int) ([]string, error) { return nil, nil }

// TranscriptPreparer
func (m *mockFullAgent) PrepareTranscript(context.Context, string) error { return nil }

// TokenCalculator
func (m *mockFullAgent) CalculateTokenUsage([]byte, int) (*TokenUsage, error) { return nil, nil } //nolint:nilnil // test mock

// SidecarImageProvider
func (m *mockFullAgent) SidecarImages(context.Context, string) ([]CompactedTranscriptAsset, error) {
	return nil, nil
}

// InventoryAwareExtractor is built-in only and deliberately has no DeclaredCaps bit.
func (m *mockFullAgent) ExtractWithSubagentInventory(context.Context, []byte, int, []SubagentReference) (InventoryExtraction, error) {
	return InventoryExtraction{}, nil
}

// ModelExtractor
func (m *mockFullAgent) ExtractModel([]byte) (string, error) { return "mock-model", nil }

// TextGenerator
func (m *mockFullAgent) GenerateText(context.Context, string, string) (string, error) {
	return "", nil
}

// OutOfBandTokenSource (mockFullAgent is a CapabilityDeclarer, so AsOutOfBandTokenSource
// must still exclude it — verifies the nonDeclarerCapability refusal).
func (m *mockFullAgent) SnapshotTokenBaseline(context.Context, string, string) (json.RawMessage, error) {
	return nil, nil
}
func (m *mockFullAgent) CalculateTokenUsageSince(context.Context, string, string, json.RawMessage) (*TokenUsage, error) {
	return nil, nil //nolint:nilnil // test mock
}

// LateTranscriptWriter (mockFullAgent is a CapabilityDeclarer, so AsLateTranscriptWriter
// must still exclude it — verifies the nonDeclarerCapability refusal).
func (m *mockFullAgent) CountTranscriptPosition([]byte) int             { return 0 }
func (m *mockFullAgent) SliceTranscriptFromPosition([]byte, int) []byte { return nil }

// StreamingTextGenerator
func (m *mockFullAgent) GenerateTextStreaming(context.Context, string, string, ProgressFn) (string, error) {
	return "", nil
}

// TranscriptCompactor
func (m *mockFullAgent) CompactTranscript(context.Context, string) (*CompactedTranscript, error) {
	return &CompactedTranscript{}, nil
}

// HookResponseWriter
func (m *mockFullAgent) WriteHookResponse(string) error { return nil }

// SubagentAwareExtractor
func (m *mockFullAgent) ExtractAllModifiedFiles([]byte, int, string) ([]string, error) {
	return nil, nil
}
func (m *mockFullAgent) CalculateTotalTokenUsage([]byte, int, string) (*TokenUsage, error) {
	return nil, nil //nolint:nilnil // test mock
}

// mockBuiltinStreamingAgent is a built-in agent that implements StreamingTextGenerator but NOT CapabilityDeclarer.
type mockBuiltinStreamingAgent struct {
	mockBaseAgent
}

func (m *mockBuiltinStreamingAgent) GenerateTextStreaming(context.Context, string, string, ProgressFn) (string, error) {
	return "", nil
}

// mockBuiltinPromptAgent is a built-in agent that implements PromptExtractor but NOT CapabilityDeclarer.
type mockBuiltinPromptAgent struct {
	mockBaseAgent
}

func (m *mockBuiltinPromptAgent) ExtractPrompts(string, int) ([]string, error) {
	return []string{"test prompt"}, nil
}

// mockBuiltinOOBAgent is a built-in agent that implements OutOfBandTokenSource
// but NOT CapabilityDeclarer.
type mockBuiltinOOBAgent struct {
	mockBaseAgent
}

func (m *mockBuiltinOOBAgent) SnapshotTokenBaseline(context.Context, string, string) (json.RawMessage, error) {
	return nil, nil
}
func (m *mockBuiltinOOBAgent) CalculateTokenUsageSince(context.Context, string, string, json.RawMessage) (*TokenUsage, error) {
	return nil, nil //nolint:nilnil // test mock
}

// mockBuiltinLateWriterAgent is a built-in agent that implements
// LateTranscriptWriter but NOT CapabilityDeclarer.
type mockBuiltinLateWriterAgent struct {
	mockBaseAgent
}

func (m *mockBuiltinLateWriterAgent) CountTranscriptPosition([]byte) int { return 0 }
func (m *mockBuiltinLateWriterAgent) SliceTranscriptFromPosition([]byte, int) []byte {
	return nil
}

// --- Tests ---

func TestAsHookSupport(t *testing.T) {
	t.Parallel()

	t.Run("not implemented", func(t *testing.T) {
		t.Parallel()
		ag := &mockBaseAgent{}
		_, ok := AsHookSupport(ag)
		if ok {
			t.Error("expected false for agent not implementing HookSupport")
		}
	})

	t.Run("builtin agent", func(t *testing.T) {
		t.Parallel()
		ag := &mockBuiltinHookAgent{}
		hs, ok := AsHookSupport(ag)
		if !ok || hs == nil {
			t.Error("expected true for built-in agent implementing HookSupport")
		}
	})

	t.Run("declared true", func(t *testing.T) {
		t.Parallel()
		ag := &mockFullAgent{caps: DeclaredCaps{Hooks: true}}
		hs, ok := AsHookSupport(ag)
		if !ok || hs == nil {
			t.Error("expected true when capability declared true")
		}
	})

	t.Run("declared false", func(t *testing.T) {
		t.Parallel()
		ag := &mockFullAgent{caps: DeclaredCaps{Hooks: false}}
		_, ok := AsHookSupport(ag)
		if ok {
			t.Error("expected false when capability declared false")
		}
	})
}

func TestAsTranscriptAnalyzer(t *testing.T) {
	t.Parallel()

	t.Run("not implemented", func(t *testing.T) {
		t.Parallel()
		_, ok := AsTranscriptAnalyzer(&mockBaseAgent{})
		if ok {
			t.Error("expected false")
		}
	})

	t.Run("declared true", func(t *testing.T) {
		t.Parallel()
		ag := &mockFullAgent{caps: DeclaredCaps{TranscriptAnalyzer: true}}
		ta, ok := AsTranscriptAnalyzer(ag)
		if !ok || ta == nil {
			t.Error("expected true")
		}
	})

	t.Run("declared false", func(t *testing.T) {
		t.Parallel()
		ag := &mockFullAgent{caps: DeclaredCaps{TranscriptAnalyzer: false}}
		_, ok := AsTranscriptAnalyzer(ag)
		if ok {
			t.Error("expected false")
		}
	})
}

func TestAsTranscriptPreparer(t *testing.T) {
	t.Parallel()

	t.Run("not implemented", func(t *testing.T) {
		t.Parallel()
		_, ok := AsTranscriptPreparer(&mockBaseAgent{})
		if ok {
			t.Error("expected false")
		}
	})

	t.Run("declared true", func(t *testing.T) {
		t.Parallel()
		ag := &mockFullAgent{caps: DeclaredCaps{TranscriptPreparer: true}}
		tp, ok := AsTranscriptPreparer(ag)
		if !ok || tp == nil {
			t.Error("expected true")
		}
	})

	t.Run("declared false", func(t *testing.T) {
		t.Parallel()
		ag := &mockFullAgent{caps: DeclaredCaps{TranscriptPreparer: false}}
		_, ok := AsTranscriptPreparer(ag)
		if ok {
			t.Error("expected false")
		}
	})
}

func TestAsSidecarImageProvider(t *testing.T) {
	t.Parallel()

	t.Run("nil agent", func(t *testing.T) {
		t.Parallel()
		provider, ok := AsSidecarImageProvider(nil)
		if ok || provider != nil {
			t.Errorf("AsSidecarImageProvider(nil) = (%v, %v), want (nil, false)", provider, ok)
		}
	})

	t.Run("not implemented", func(t *testing.T) {
		t.Parallel()
		provider, ok := AsSidecarImageProvider(&mockBaseAgent{})
		if ok || provider != nil {
			t.Errorf("AsSidecarImageProvider(base agent) = (%v, %v), want (nil, false)", provider, ok)
		}
	})

	t.Run("ignores capability declarations", func(t *testing.T) {
		t.Parallel()
		provider, ok := AsSidecarImageProvider(&mockFullAgent{})
		if !ok || provider == nil {
			t.Errorf("AsSidecarImageProvider(declarer) = (%v, %v), want non-nil/true", provider, ok)
		}
	})
}

func TestAsTokenCalculator(t *testing.T) {
	t.Parallel()

	t.Run("not implemented", func(t *testing.T) {
		t.Parallel()
		_, ok := AsTokenCalculator(&mockBaseAgent{})
		if ok {
			t.Error("expected false")
		}
	})

	t.Run("declared true", func(t *testing.T) {
		t.Parallel()
		ag := &mockFullAgent{caps: DeclaredCaps{TokenCalculator: true}}
		tc, ok := AsTokenCalculator(ag)
		if !ok || tc == nil {
			t.Error("expected true")
		}
	})

	t.Run("declared false", func(t *testing.T) {
		t.Parallel()
		ag := &mockFullAgent{caps: DeclaredCaps{TokenCalculator: false}}
		_, ok := AsTokenCalculator(ag)
		if ok {
			t.Error("expected false")
		}
	})
}

func TestAsInventoryAwareExtractor(t *testing.T) {
	t.Parallel()

	t.Run("not implemented", func(t *testing.T) {
		t.Parallel()
		_, ok := AsInventoryAwareExtractor(&mockBaseAgent{})
		if ok {
			t.Error("expected false")
		}
	})

	t.Run("implemented without declared capability", func(t *testing.T) {
		t.Parallel()
		extractor, ok := AsInventoryAwareExtractor(&mockFullAgent{})
		if !ok || extractor == nil {
			t.Error("expected built-in-only type assertion to succeed")
		}
	})
}

func TestAsModelExtractor(t *testing.T) {
	t.Parallel()

	// AsModelExtractor is an ungated, built-in-only helper (no DeclaredCaps
	// field): implementing the interface is sufficient.
	t.Run("not implemented", func(t *testing.T) {
		t.Parallel()
		_, ok := AsModelExtractor(&mockBaseAgent{})
		if ok {
			t.Error("expected false")
		}
	})

	t.Run("implemented", func(t *testing.T) {
		t.Parallel()
		me, ok := AsModelExtractor(&mockFullAgent{})
		if !ok || me == nil {
			t.Error("expected true")
		}
	})

	t.Run("nil agent", func(t *testing.T) {
		t.Parallel()
		_, ok := AsModelExtractor(nil)
		if ok {
			t.Error("expected false")
		}
	})
}

func TestAsTextGenerator(t *testing.T) {
	t.Parallel()

	t.Run("not implemented", func(t *testing.T) {
		t.Parallel()
		_, ok := AsTextGenerator(&mockBaseAgent{})
		if ok {
			t.Error("expected false")
		}
	})

	t.Run("declared true", func(t *testing.T) {
		t.Parallel()
		ag := &mockFullAgent{caps: DeclaredCaps{TextGenerator: true}}
		tg, ok := AsTextGenerator(ag)
		if !ok || tg == nil {
			t.Error("expected true")
		}
	})

	t.Run("declared false", func(t *testing.T) {
		t.Parallel()
		ag := &mockFullAgent{caps: DeclaredCaps{TextGenerator: false}}
		_, ok := AsTextGenerator(ag)
		if ok {
			t.Error("expected false")
		}
	})
}

func TestAsHookResponseWriter(t *testing.T) {
	t.Parallel()

	t.Run("not implemented", func(t *testing.T) {
		t.Parallel()
		_, ok := AsHookResponseWriter(&mockBaseAgent{})
		if ok {
			t.Error("expected false")
		}
	})

	t.Run("declared true", func(t *testing.T) {
		t.Parallel()
		ag := &mockFullAgent{caps: DeclaredCaps{HookResponseWriter: true}}
		hrw, ok := AsHookResponseWriter(ag)
		if !ok || hrw == nil {
			t.Error("expected true")
		}
	})

	t.Run("declared false", func(t *testing.T) {
		t.Parallel()
		ag := &mockFullAgent{caps: DeclaredCaps{HookResponseWriter: false}}
		_, ok := AsHookResponseWriter(ag)
		if ok {
			t.Error("expected false")
		}
	})
}

func TestAsTranscriptCompactor(t *testing.T) {
	t.Parallel()

	t.Run("not implemented", func(t *testing.T) {
		t.Parallel()
		_, ok := AsTranscriptCompactor(&mockBaseAgent{})
		if ok {
			t.Error("expected false")
		}
	})

	t.Run("declared true", func(t *testing.T) {
		t.Parallel()
		ag := &mockFullAgent{caps: DeclaredCaps{CompactTranscript: true}}
		tc, ok := AsTranscriptCompactor(ag)
		if !ok || tc == nil {
			t.Error("expected true")
		}
	})

	t.Run("declared false", func(t *testing.T) {
		t.Parallel()
		ag := &mockFullAgent{caps: DeclaredCaps{CompactTranscript: false}}
		_, ok := AsTranscriptCompactor(ag)
		if ok {
			t.Error("expected false")
		}
	})
}

func TestAsSubagentAwareExtractor(t *testing.T) {
	t.Parallel()

	t.Run("not implemented", func(t *testing.T) {
		t.Parallel()
		_, ok := AsSubagentAwareExtractor(&mockBaseAgent{})
		if ok {
			t.Error("expected false")
		}
	})

	t.Run("declared true", func(t *testing.T) {
		t.Parallel()
		ag := &mockFullAgent{caps: DeclaredCaps{SubagentAwareExtractor: true}}
		sae, ok := AsSubagentAwareExtractor(ag)
		if !ok || sae == nil {
			t.Error("expected true")
		}
	})

	t.Run("declared false", func(t *testing.T) {
		t.Parallel()
		ag := &mockFullAgent{caps: DeclaredCaps{SubagentAwareExtractor: false}}
		_, ok := AsSubagentAwareExtractor(ag)
		if ok {
			t.Error("expected false")
		}
	})
}

func TestAsOutOfBandTokenSource(t *testing.T) {
	t.Parallel()

	t.Run("nil agent", func(t *testing.T) {
		t.Parallel()
		_, ok := AsOutOfBandTokenSource(nil)
		if ok {
			t.Error("expected false for nil agent")
		}
	})

	t.Run("not implemented", func(t *testing.T) {
		t.Parallel()
		_, ok := AsOutOfBandTokenSource(&mockBaseAgent{})
		if ok {
			t.Error("expected false for agent not implementing OutOfBandTokenSource")
		}
	})

	t.Run("builtin agent", func(t *testing.T) {
		t.Parallel()
		src, ok := AsOutOfBandTokenSource(&mockBuiltinOOBAgent{})
		if !ok || src == nil {
			t.Error("expected true for built-in agent implementing OutOfBandTokenSource")
		}
	})

	t.Run("capability declarer excluded", func(t *testing.T) {
		t.Parallel()
		// mockFullAgent implements the interface but is a CapabilityDeclarer
		// (external agent), so it must be excluded.
		_, ok := AsOutOfBandTokenSource(&mockFullAgent{})
		if ok {
			t.Error("expected false for CapabilityDeclarer agent")
		}
	})
}

func TestAsLateTranscriptWriter(t *testing.T) {
	t.Parallel()

	t.Run("nil agent", func(t *testing.T) {
		t.Parallel()
		_, ok := AsLateTranscriptWriter(nil)
		if ok {
			t.Error("expected false for nil agent")
		}
	})

	t.Run("not implemented", func(t *testing.T) {
		t.Parallel()
		_, ok := AsLateTranscriptWriter(&mockBaseAgent{})
		if ok {
			t.Error("expected false for agent not implementing LateTranscriptWriter")
		}
	})

	t.Run("builtin agent", func(t *testing.T) {
		t.Parallel()
		lw, ok := AsLateTranscriptWriter(&mockBuiltinLateWriterAgent{})
		if !ok || lw == nil {
			t.Error("expected true for built-in agent implementing LateTranscriptWriter")
		}
	})

	t.Run("capability declarer excluded", func(t *testing.T) {
		t.Parallel()
		_, ok := AsLateTranscriptWriter(&mockFullAgent{})
		if ok {
			t.Error("expected false for CapabilityDeclarer agent")
		}
	})
}

func TestAsPromptExtractor(t *testing.T) {
	t.Parallel()

	t.Run("not implemented", func(t *testing.T) {
		t.Parallel()
		_, ok := AsPromptExtractor(&mockBaseAgent{})
		if ok {
			t.Error("expected false for agent not implementing PromptExtractor")
		}
	})

	t.Run("builtin agent", func(t *testing.T) {
		t.Parallel()
		ag := &mockBuiltinPromptAgent{}
		pe, ok := AsPromptExtractor(ag)
		if !ok || pe == nil {
			t.Error("expected true for built-in agent implementing PromptExtractor")
		}
	})

	t.Run("declared with TranscriptAnalyzer true", func(t *testing.T) {
		t.Parallel()
		ag := &mockFullAgent{caps: DeclaredCaps{TranscriptAnalyzer: true}}
		pe, ok := AsPromptExtractor(ag)
		if !ok || pe == nil {
			t.Error("expected true when TranscriptAnalyzer capability declared true")
		}
	})

	t.Run("declared with TranscriptAnalyzer false", func(t *testing.T) {
		t.Parallel()
		ag := &mockFullAgent{caps: DeclaredCaps{TranscriptAnalyzer: false}}
		_, ok := AsPromptExtractor(ag)
		if ok {
			t.Error("expected false when TranscriptAnalyzer capability declared false")
		}
	})

	t.Run("nil agent", func(t *testing.T) {
		t.Parallel()
		_, ok := AsPromptExtractor(nil)
		if ok {
			t.Error("expected false for nil agent")
		}
	})
}

func TestAsStreamingTextGenerator(t *testing.T) {
	t.Parallel()

	t.Run("not implemented", func(t *testing.T) {
		t.Parallel()
		ag := &mockBaseAgent{}
		_, ok := AsStreamingTextGenerator(ag)
		if ok {
			t.Error("expected false for agent not implementing StreamingTextGenerator")
		}
	})

	t.Run("builtin agent", func(t *testing.T) {
		t.Parallel()
		ag := &mockBuiltinStreamingAgent{}
		stg, ok := AsStreamingTextGenerator(ag)
		if !ok || stg == nil {
			t.Error("expected true for built-in agent implementing StreamingTextGenerator")
		}
	})

	t.Run("declared true", func(t *testing.T) {
		t.Parallel()
		ag := &mockFullAgent{caps: DeclaredCaps{StreamingTextGenerator: true}}
		stg, ok := AsStreamingTextGenerator(ag)
		if !ok || stg == nil {
			t.Error("expected true when capability declared true")
		}
	})

	t.Run("declared false", func(t *testing.T) {
		t.Parallel()
		ag := &mockFullAgent{caps: DeclaredCaps{StreamingTextGenerator: false}}
		_, ok := AsStreamingTextGenerator(ag)
		if ok {
			t.Error("expected false when capability declared false")
		}
	})
}

// mockLocatorAgent implements the capabilities that callers used to reach by
// inline type assertion. None of them has a DeclaredCaps field.
type mockLocatorAgent struct {
	mockBaseAgent
}

func (m *mockLocatorAgent) DiscoverReviewSkills(context.Context) ([]DiscoveredSkill, error) {
	return nil, nil
}
func (m *mockLocatorAgent) ResolveRestoredSessionFile(string, string, []byte) (string, error) {
	return "", nil
}
func (m *mockLocatorAgent) ProtectedFiles() []string                             { return nil }
func (m *mockLocatorAgent) HookConfigRelPath() string                            { return "" }
func (m *mockLocatorAgent) ResolveSessionFileCandidates(string, string) []string { return nil }

// mockDeclaringLocatorAgent is mockLocatorAgent as an external agent that
// declares nothing. These capabilities have no declaration to make, so it must
// still be accepted: the external adapter forwards ProtectedFiles this way.
type mockDeclaringLocatorAgent struct {
	mockLocatorAgent
}

func (m *mockDeclaringLocatorAgent) DeclaredCapabilities() DeclaredCaps { return DeclaredCaps{} }

func TestUndeclaredCapabilityHelpers(t *testing.T) {
	t.Parallel()

	helpers := map[string]func(Agent) bool{
		"AsSkillDiscoverer": func(ag Agent) bool {
			_, ok := AsSkillDiscoverer(ag)
			return ok
		},
		"AsRestoredSessionPathResolver": func(ag Agent) bool {
			_, ok := AsRestoredSessionPathResolver(ag)
			return ok
		},
		"AsProtectedFilesProvider": func(ag Agent) bool {
			_, ok := AsProtectedFilesProvider(ag)
			return ok
		},
		"AsHookConfigLocator": func(ag Agent) bool {
			_, ok := AsHookConfigLocator(ag)
			return ok
		},
		"AsSessionFileCandidatesProvider": func(ag Agent) bool {
			_, ok := AsSessionFileCandidatesProvider(ag)
			return ok
		},
	}

	cases := []struct {
		name string
		ag   Agent
		want bool
	}{
		{"nil agent", nil, false},
		{"not implemented", &mockBaseAgent{}, false},
		{"builtin agent", &mockLocatorAgent{}, true},
		{"capability declarer", &mockDeclaringLocatorAgent{}, true},
	}

	for name, resolve := range helpers {
		for _, tc := range cases {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				if got := resolve(tc.ag); got != tc.want {
					t.Errorf("%s(%s) ok = %v, want %v", name, tc.name, got, tc.want)
				}
			})
		}
	}
}

// mockBuiltinReadOnlyParserAgent is a built-in agent whose hook parser only reads.
type mockBuiltinReadOnlyParserAgent struct {
	mockBaseAgent
}

func (m *mockBuiltinReadOnlyParserAgent) HookParseIsReadOnly() {}

// mockDeclarerReadOnlyParserAgent claims the marker but is a CapabilityDeclarer.
type mockDeclarerReadOnlyParserAgent struct {
	mockFullAgent
}

func (m *mockDeclarerReadOnlyParserAgent) HookParseIsReadOnly() {}

func TestAsReadOnlyHookParser(t *testing.T) {
	t.Parallel()
	if _, ok := AsReadOnlyHookParser(nil); ok {
		t.Error("nil agent")
	}
	if _, ok := AsReadOnlyHookParser(&mockBaseAgent{}); ok {
		t.Error("agent without the marker")
	}
	if _, ok := AsReadOnlyHookParser(&mockBuiltinReadOnlyParserAgent{}); !ok {
		t.Error("built-in agent with the marker")
	}
	if _, ok := AsReadOnlyHookParser(&mockDeclarerReadOnlyParserAgent{}); ok {
		t.Error("an external agent's parser is its own binary: never read-only")
	}
}
