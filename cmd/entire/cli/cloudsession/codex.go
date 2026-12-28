package cloudsession

import "os"

// CodexCloudHint recognizes the pair observed in a native Codex Cloud shell.
// A nested process can inherit both. This is only a diagnostic hint, never
// authority to enable capture, select a session or change checkpoint routing.
func CodexCloudHint() bool {
	return os.Getenv("CODEX_CAAS_SESSION_ID") != "" && os.Getenv("CODEX_ENVIRONMENT_ID") != ""
}
