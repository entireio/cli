package auth

import (
	"strings"

	"github.com/entireio/auth-go/tokenmanager"
)

// validateIssuer reports whether a tokenmanager could be built for issuer:
// an https origin, or an http loopback origin when allowInsecureHTTP is set.
func validateIssuer(issuer string, allowInsecureHTTP bool) error {
	_, err := tokenmanager.New(tokenmanager.Config{
		Issuer:            strings.TrimRight(issuer, "/"),
		ClientID:          oauthClientID,
		Store:             contextTokenStore{},
		AllowInsecureHTTP: allowInsecureHTTP,
	})
	return err //nolint:wrapcheck // the library's own validation error
}
