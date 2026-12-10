package redact

import "testing"

// DB_PASS, MYSQL_PASS and REDIS_PASS previously slipped past the DB-prefixed
// key shape, which recognised only the password/passwd/pwd spellings.
func TestString_DBVendorPassSegmentRedacted(t *testing.T) {
	t.Parallel()
	assertStringRedactionCases(t, []stringRedactionCase{
		{
			name:  "db_pass",
			input: `DB_PASS=Xk9fQ2mZ7pLw`,
			want:  `DB_PASS=REDACTED`,
		},
		{
			name:  "mysql_pass",
			input: `MYSQL_PASS=Xk9fQ2mZ7pLw`,
			want:  `MYSQL_PASS=REDACTED`,
		},
		{
			name:  "redis_pass quoted",
			input: `REDIS_PASS="Xk9fQ2mZ7pLw"`,
			want:  `REDIS_PASS="REDACTED"`,
		},
		{
			name:  "mysql_root_pass",
			input: `MYSQL_ROOT_PASS=Xk9fQ2mZ7pLw`,
			want:  `MYSQL_ROOT_PASS=REDACTED`,
		},
		{
			name:  "pass glued to vendor prefix",
			input: `MYSQLPASS=Xk9fQ2mZ7pLw`,
			want:  `MYSQLPASS=REDACTED`,
		},
	})
}

// A bare `pass` segment must not swallow words that merely end in it, and a
// passphrase key must not catch its own look-alikes.
func TestString_PassKeyLookAlikesPreserved(t *testing.T) {
	t.Parallel()
	for _, in := range []string{
		`DB_BYPASS=hunter2hunter2`,
		`REDIS_COMPASS=hunter2hunter2`,
		`DB_PASSES=hunter2hunter2`,
		`DB_PASS_FILE=/etc/pass`,
		`PASSPHRASE_HINT=some words here`,
		`passport_id=hunter2hunter2`,
	} {
		if got := String(in); got != in {
			t.Errorf("over-redacted %q as %q", in, got)
		}
	}
}

func TestString_PassphraseKeysRedacted(t *testing.T) {
	t.Parallel()
	assertStringRedactionCases(t, []stringRedactionCase{
		{
			name:  "exported gpg passphrase",
			input: `export GPG_PASSPHRASE=MyS3cretPhrase`,
			want:  `export GPG_PASSPHRASE=REDACTED`,
		},
		{
			name:  "quoted multi-word passphrase",
			input: `PASSPHRASE="correct horse battery staple"`,
			want:  `PASSPHRASE="REDACTED"`,
		},
	})
}

func TestJSONLContent_PassphraseAndDBPassKeysRedacted(t *testing.T) {
	t.Parallel()
	out := mustJSONLContent(t, `{"input":{"passphrase":"Xk9fQ2mZ7pLw","db_pass":"Xk9fQ2mZ7pLw"}}`)
	if got, want := out, `{"input":{"passphrase":"REDACTED","db_pass":"REDACTED"}}`; got != want {
		t.Fatalf("JSONLContent() = %q, want %q", got, want)
	}
}
