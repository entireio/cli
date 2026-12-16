package testutil

import "os"

// Object formats the e2e suite can create its repositories in. Selected per run
// by E2E_OBJECT_FORMAT, which TestMain validates.
const (
	ObjectFormatSHA1   = "sha1"
	ObjectFormatSHA256 = "sha256"
)

// ObjectFormat reports the object format of the repositories the suite
// creates, defaulting to SHA-1.
func ObjectFormat() string {
	if os.Getenv("E2E_OBJECT_FORMAT") == ObjectFormatSHA256 {
		return ObjectFormatSHA256
	}
	return ObjectFormatSHA1
}

// InitArgs returns the arguments of a git init that creates a repository in
// ObjectFormat, followed by args.
func InitArgs(args ...string) []string {
	return append([]string{"init", "--object-format=" + ObjectFormat()}, args...)
}
