package redact

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

func addressOnlyConfig() *PIIConfig {
	return &PIIConfig{
		Enabled:    true,
		Categories: map[PIICategory]bool{PIIAddress: true},
	}
}

func TestDetectPII_EuropeanAddresses(t *testing.T) {
	t.Parallel()
	cfg := addressOnlyConfig()
	tests := []struct{ input, want string }{
		// The street line is replaced; postal code and city stay.
		{"Via Roma 12, 20121 Milano", "[REDACTED_ADDRESS], 20121 Milano"},
		{"Calle Mayor 5, 28013 Madrid", "[REDACTED_ADDRESS], 28013 Madrid"},
		{"12 rue de la Paix, 75002 Paris", "[REDACTED_ADDRESS], 75002 Paris"},
		{"Hauptstraße 12, 10115 Berlin", "[REDACTED_ADDRESS], 10115 Berlin"},

		// Italian
		{"ship to Piazza del Duomo 1 please", "ship to [REDACTED_ADDRESS] please"},
		{"Via Giuseppe Garibaldi, 5", "[REDACTED_ADDRESS]"},
		{"Corso Vittorio Emanuele II 15", "[REDACTED_ADDRESS]"},
		{"Via dei Mille 3/A", "[REDACTED_ADDRESS]"},
		{"Via Verdi 12/14", "[REDACTED_ADDRESS]"},
		{"Via Roma 12/bis", "[REDACTED_ADDRESS]"},
		{"Via Roma 12/14A, 20121 Milano", "[REDACTED_ADDRESS], 20121 Milano"},
		// A sub-number does not take the next street's type.
		{"Via Roma 1 / Via Milano 2", "[REDACTED_ADDRESS] / [REDACTED_ADDRESS]"},
		{"Viale dell'Indipendenza 8", "[REDACTED_ADDRESS]"},
		{"Largo Sant'Ambrogio 2", "[REDACTED_ADDRESS]"},
		{"Via Roma n. 12", "[REDACTED_ADDRESS]"},
		{"Via XX Settembre 20", "[REDACTED_ADDRESS]"},
		{"Via 20 Settembre 97", "[REDACTED_ADDRESS]"},
		// A four-digit house number after a month is not taken as the year.
		{"Via XX Settembre 1234, 20121 Milano", "[REDACTED_ADDRESS], 20121 Milano"},
		{"Via XX Settembre 1234 20121 Milano", "[REDACTED_ADDRESS] 20121 Milano"},
		// A year still counts when a house number follows it.
		{"Via XX Settembre 1870 12, 00187 Roma", "[REDACTED_ADDRESS], 00187 Roma"},

		// Spanish
		{"Calle de Alcalá, 42", "[REDACTED_ADDRESS]"},
		{"Avenida de la Constitución 3", "[REDACTED_ADDRESS]"},
		{"Paseo de la Castellana 259", "[REDACTED_ADDRESS]"},
		{"C/ Mayor 5", "[REDACTED_ADDRESS]"},
		{"C/Mayor 5", "[REDACTED_ADDRESS]"},
		{"Plaza Mayor nº 1", "[REDACTED_ADDRESS]"},
		{"Avda. Diagonal 640", "[REDACTED_ADDRESS]"},
		{"Calle Mayor n.º 1", "[REDACTED_ADDRESS]"},
		{"Calle Mayor 5/2B", "[REDACTED_ADDRESS]"},
		{"Avenida 9 de Julio 1000", "[REDACTED_ADDRESS]"},
		{"Calle 2 de Mayo 1234 28004 Madrid", "[REDACTED_ADDRESS] 28004 Madrid"},

		// French
		{"5 avenue des Champs-Élysées", "[REDACTED_ADDRESS]"},
		{"8 bis boulevard Saint-Germain", "[REDACTED_ADDRESS]"},
		{"3 place Vendôme", "[REDACTED_ADDRESS]"},
		{"12, rue de l'Université", "[REDACTED_ADDRESS]"},
		{"1 rue d'Alésia", "[REDACTED_ADDRESS]"},
		{"12 Rue du Faubourg Saint-Honoré", "[REDACTED_ADDRESS]"},
		{"12 B rue de la Paix", "[REDACTED_ADDRESS]"},
		{"12 rue du 8 Mai 1945, 75000 Paris", "[REDACTED_ADDRESS], 75000 Paris"},
		{"12 rue du 8 Mai 75000 Paris", "[REDACTED_ADDRESS] 75000 Paris"},
		// A word in capitals after the name is not a roman numeral, so the
		// street line still ends at the name.
		{"12 rue de la Paix ID: 7", "[REDACTED_ADDRESS] ID: 7"},
		{"12 rue de la Paix VERSAILLES", "[REDACTED_ADDRESS] VERSAILLES"},
		{"12 rue Victor Hugo\tIDF\t75002", "[REDACTED_ADDRESS]\tIDF\t75002"},
		{"12 rue Lecourbe Paris XV", "[REDACTED_ADDRESS]"},
		// No house number ends a French name, so title-case words after it
		// on the same line are replaced with it.
		{"12 rue de la Paix Paris France", "[REDACTED_ADDRESS]"},

		// German
		{"Karl-Marx-Straße 5", "[REDACTED_ADDRESS]"},
		{"Berliner Str. 5", "[REDACTED_ADDRESS]"},
		{"Goethestr. 10", "[REDACTED_ADDRESS]"},
		{"Lindenallee 4a", "[REDACTED_ADDRESS]"},
		{"Bahnhofstrasse 1", "[REDACTED_ADDRESS]"},
		{"Frankfurter Allee 11", "[REDACTED_ADDRESS]"},
		{"Johann-Sebastian-Bachstraße 12", "[REDACTED_ADDRESS]"},
		{"Konrad-Adenauer-Platz 1", "[REDACTED_ADDRESS]"},
		{"Hauptstraße\t12", "[REDACTED_ADDRESS]"},
		{"Alte Schönhauser Straße 7", "[REDACTED_ADDRESS]"},
		{"Große Hamburger Straße 7", "[REDACTED_ADDRESS]"},
		{"Alte Jakobstraße 5", "[REDACTED_ADDRESS]"},

		// Decomposed accents (e followed by U+0301) stay inside the name.
		{"12 rue de la Re\u0301publique", "[REDACTED_ADDRESS]"},
		{"3 place de l'E\u0301glise", "[REDACTED_ADDRESS]"},
		{"2 alle\u0301e des Roses", "[REDACTED_ADDRESS]"},
		{"12 rue du 8 fe\u0301vrier 1962", "[REDACTED_ADDRESS]"},
		{"3 place du 15 Aou\u0302t", "[REDACTED_ADDRESS]"},

		// A postal code right after a comma is not a decimal.
		{"Via Roma 12,20121 Milano", "[REDACTED_ADDRESS],20121 Milano"},
		{"Hauptstraße 12,10115 Berlin", "[REDACTED_ADDRESS],10115 Berlin"},

		// A street type joined onto a word does not start a match, and does
		// not hide the street line after it.
		{"xVia Foo Via Roma 12", "xVia Foo [REDACTED_ADDRESS]"},

		// A match stays on its line: the French name has no house number
		// after it to stop it, so it must not run on into a heading.
		{"12 rue de la Paix\nDeployment Status", "[REDACTED_ADDRESS]\nDeployment Status"},
		{"Via Roma\n12 tests passed", "Via Roma\n12 tests passed"},
		{"Hauptstraße\n12 files", "Hauptstraße\n12 files"},

		// Both shapes in one string.
		{"from Via Roma 12 to 123 Main Street", "from [REDACTED_ADDRESS] to [REDACTED_ADDRESS]"},

		// A no-break space separates the parts like a space does; French
		// typography puts one between the number and the street type.
		{"12\u00a0rue de la Paix, 75002 Paris", "[REDACTED_ADDRESS], 75002 Paris"},
		{"12\u202frue de la Paix", "[REDACTED_ADDRESS]"},
		{"Via\u00a0Roma\u00a012", "[REDACTED_ADDRESS]"},
		{"Hauptstraße\u00a012", "[REDACTED_ADDRESS]"},

		// A house number range is one house number.
		{"Via Roma 12-14, 20121 Milano", "[REDACTED_ADDRESS], 20121 Milano"},
		{"Calle Mayor 5\u201311", "[REDACTED_ADDRESS]"},
		{"12-14 rue de la Paix", "[REDACTED_ADDRESS]"},
		{"Hauptstraße 12-14a", "[REDACTED_ADDRESS]"},

		// An abbreviated German type may run straight into the number.
		{"Berliner Str.5", "[REDACTED_ADDRESS]"},
		{"Hauptstr.5, 10115 Berlin", "[REDACTED_ADDRESS], 10115 Berlin"},

		// French in capitals, the form La Poste asks for on mail.
		{"M. Jean Dupont\n12 RUE DE LA PAIX\n75002 PARIS", "M. Jean Dupont\n[REDACTED_ADDRESS]\n75002 PARIS"},
		{"8 BIS BOULEVARD SAINT-GERMAIN", "[REDACTED_ADDRESS]"},
		{"12 RUE DU 8 MAI 1945, 75000 PARIS", "[REDACTED_ADDRESS], 75000 PARIS"},
		{"3 ALLEE DES ROSES", "[REDACTED_ADDRESS]"},
		{"3 ALLÉE DES ROSES", "[REDACTED_ADDRESS]"},
		{"1 RUE D'ALÉSIA 75014 PARIS", "[REDACTED_ADDRESS] 75014 PARIS"},
		{"12 BD HAUSSMANN", "[REDACTED_ADDRESS]"},
		// A name in capitals ends where a title-case word starts.
		{"12 RUE DE LA PAIX Paris", "[REDACTED_ADDRESS] Paris"},

		// French abbreviations.
		{"12 bd Haussmann, 75009 Paris", "[REDACTED_ADDRESS], 75009 Paris"},
		{"5 av. Foch, 75116 Paris", "[REDACTED_ADDRESS], 75116 Paris"},
		{"5 Av Foch", "[REDACTED_ADDRESS]"},
		{"3 pl. Vendôme", "[REDACTED_ADDRESS]"},
		{"7 ch. des Vignes", "[REDACTED_ADDRESS]"},
		{"15 fg Saint-Antoine", "[REDACTED_ADDRESS]"},

		// More French types, and a type without its accent.
		{"25 route de Lyon", "[REDACTED_ADDRESS]"},
		{"3 cours Mirabeau, 13100 Aix-en-Provence", "[REDACTED_ADDRESS], 13100 Aix-en-Provence"},
		{"14 passage Brady", "[REDACTED_ADDRESS]"},
		{"40 faubourg Saint-Honoré", "[REDACTED_ADDRESS]"},
		{"7 promenade des Anglais", "[REDACTED_ADDRESS]"},
		{"5 chaussée d'Antin", "[REDACTED_ADDRESS]"},
		{"18 rond-point des Champs-Élysées", "[REDACTED_ADDRESS]"},
		{"2 allee des Roses", "[REDACTED_ADDRESS]"},
		{"2 cite Falguière", "[REDACTED_ADDRESS]"},

		// French names joined by et, and a quater house number.
		{"5 rue Pierre et Marie Curie", "[REDACTED_ADDRESS]"},
		{"12 quater rue de la Paix", "[REDACTED_ADDRESS]"},

		// A capitalized French type after a word is still an address when
		// the type is French only, the name is French, or the word is.
		{"Jean Dupont, 12 Rue Lecourbe", "Jean Dupont, [REDACTED_ADDRESS]"},
		{"habite au 12 Rue Lecourbe", "habite au [REDACTED_ADDRESS]"},
		{"Jean Dupont 12 Rue Lecourbe", "Jean Dupont [REDACTED_ADDRESS]"},
		{"Mairie 2 Place de l'Hôtel de Ville", "Mairie [REDACTED_ADDRESS]"},
		{"Hotel 15 Place Vendôme", "Hotel [REDACTED_ADDRESS]"},
		{"Société Générale 29 Boulevard Haussmann", "Société Générale [REDACTED_ADDRESS]"},
		{"Contact 25 ROUTE DE LYON", "Contact [REDACTED_ADDRESS]"},
	}
	for _, tt := range tests {
		if got := redactPIIOnly(cfg, tt.input); got != tt.want {
			t.Errorf("redactPIIOnly(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

// TestDetectPII_USAddressProseLookalikes pins the current over-redaction of
// US-style street lines whose comma tail is ordinary prose, not a city.
// Over-redaction is the safe direction for a PII filter; these cases pin the
// behaviour so a future change is deliberate. Reported by rennf93 on the PR.
func TestDetectPII_USAddressProseLookalikes(t *testing.T) {
	t.Parallel()
	cfg := addressOnlyConfig()
	tests := []struct{ input, want string }{
		{"12 High St, Started the meeting", "[REDACTED_ADDRESS] the meeting"},
		{"7 Elm St, Bob's place", "[REDACTED_ADDRESS]'s place"},
	}
	for _, tt := range tests {
		if got := redactPIIOnly(cfg, tt.input); got != tt.want {
			t.Errorf("redactPIIOnly(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestDetectPII_EuropeanAddressLookalikes(t *testing.T) {
	t.Parallel()
	cfg := addressOnlyConfig()
	tests := []string{
		// Via in prose: the name must be a title-case word, and a
		// lowercase via is English (via Python 3), not a street type.
		"Via SSH 22",
		"Via CLI 2",
		"Via the API 2",
		"installed via Python 3",
		// A house number that continues as a decimal or version.
		"Via Node 18.2",
		"Via Node 18,2",
		"Hauptstraße 12,5 km",
		"Heldeplatz 2.0MB",
		// rue in identifiers.
		"rue_de_la_paix 12",
		// C/ in a path.
		"docs/C/Readme 2",
		"item12 rue de la Paix",
		"getRue(12)",
		// Plaza as a product name.
		"Plaza 2.0",
		"Plaza API v2",
		"the Plaza Hotel",
		// Part of a longer word or number.
		"xHauptstraße 12",
		"Hauptstraße 12345",
		"Hauptstraße 12px",
		"Via Roma 12345",
		// A suffix only counts on a title-case street word.
		"String 12",
		"Weg 5",
		"hauptstraße 12",
		// A day or roman numeral only starts a name before a month.
		"Via XX Docker 3",
		"Via 2 Factor 3",
		// A capitalized French type that is also an English word, with an
		// English name, after a word: a Title Case or all-caps line.
		"## Step 1 Place Your Order Now",
		"Top 10 Avenue Capital Partners Fund",
		"Phase\t2 Place Order",
		"Version 2 Route Handlers",
		"ERROR 404 ROUTE NOT FOUND",
		"STEP 1 PLACE YOUR ORDER",
		// Abbreviations that are English count only with their period.
		"see 4 ch Introduction",
		"select 2 all Items",
		// A word in capitals is not a French type on its own.
		"3 ROUTES",
	}
	for _, input := range tests {
		if got := redactPIIOnly(cfg, input); got != input {
			t.Errorf("redactPIIOnly(%q) = %q, want unchanged", input, got)
		}
	}
}

func TestDetectPII_EuropeanAddressNeedsCategory(t *testing.T) {
	t.Parallel()
	cfg := &PIIConfig{
		Enabled:    true,
		Categories: map[PIICategory]bool{PIIEmail: true, PIIPhone: true, PIIIP: true},
	}
	for _, input := range []string{"Via Roma 12", "12 rue de la Paix", "Hauptstraße 12"} {
		if got := redactPIIOnly(cfg, input); got != input {
			t.Errorf("redactPIIOnly(%q) with address off = %q, want unchanged", input, got)
		}
	}
}

func TestHasStreetKeyword(t *testing.T) {
	t.Parallel()
	tests := []struct {
		s    string
		k    streetKeyword
		want bool
	}{
		{"12 rue de la Paix", streetKeyword{word: "rue"}, true},
		{"return true if ok", streetKeyword{word: "rue"}, false},
		{"Caller ID", streetKeyword{word: "Calle"}, false},
		{"Calle", streetKeyword{word: "Calle"}, false},
		{`to:\nVia Roma 12`, streetKeyword{word: "Via"}, true},
		{"C/Mayor 5", streetKeyword{word: "C/", nameFollows: true}, true},
		{"Hauptstraße 12", streetKeyword{word: "straße", inWord: true}, true},
		{"Hauptstraße 12", streetKeyword{word: "straße"}, false},
		{"str.join(parts)", streetKeyword{word: "str.", inWord: true}, false},
		// A later occurrence counts when an earlier one does not.
		{"true, then 3 rue Royale", streetKeyword{word: "rue"}, true},
		{"12\u00a0rue de la Paix", streetKeyword{word: "rue", numberBefore: true}, true},
		{"Via\u00a0Roma 12", streetKeyword{word: "Via"}, true},
		{"Goethestr.10", streetKeyword{word: "str.", inWord: true}, true},
		// A French type needs a house number before it.
		{"in place of it", streetKeyword{word: "place", numberBefore: true}, false},
		{"a new avenue for growth", streetKeyword{word: "avenue", numberBefore: true}, false},
		{"12 rue de la Paix", streetKeyword{word: "rue", numberBefore: true}, true},
		{"12, rue de la Paix", streetKeyword{word: "rue", numberBefore: true}, true},
		{"8 bis boulevard Saint-Germain", streetKeyword{word: "boulevard", numberBefore: true}, true},
		{"8bis boulevard Saint-Germain", streetKeyword{word: "boulevard", numberBefore: true}, true},
		{"12 B rue de la Paix", streetKeyword{word: "rue", numberBefore: true}, true},
		{"12-14 rue de la Paix", streetKeyword{word: "rue", numberBefore: true}, true},
		{"12 quater rue de la Paix", streetKeyword{word: "rue", numberBefore: true}, true},
	}
	for _, tt := range tests {
		if got := hasStreetKeyword(tt.s, tt.k); got != tt.want {
			t.Errorf("hasStreetKeyword(%q, %+v) = %v, want %v", tt.s, tt.k, got, tt.want)
		}
	}
}

// TestEuropeanStreetTypes checks every listed street type end to end: the
// prefilter lets a street line with it through, and its pattern matches the
// whole line.
func TestEuropeanStreetTypes(t *testing.T) {
	t.Parallel()
	type line struct {
		re   *regexp.Regexp
		text string
	}
	var lines []line
	add := func(re *regexp.Regexp, format string, types []string) {
		for _, ty := range types {
			lines = append(lines, line{re, fmt.Sprintf(format, ty)})
			if d := euDecomposed.Replace(ty); d != ty {
				lines = append(lines, line{re, fmt.Sprintf(format, d)})
			}
		}
	}
	add(italianAddressRegex, "%s Roma 12", italianStreetTypes)
	add(spanishAddressRegex, "%s Mayor 5", spanishStreetTypes)
	add(spanishSlashAddressRegex, "%s Mayor 5", []string{"C/"})
	add(frenchAddressRegex, "12 %s de la Paix", frenchMixedTypes)
	add(frenchAddressRegex, "12 %s DE LA PAIX", frenchUpperTypes)
	add(germanAddressRegex, "Haupt%s 12", germanStreetTypes)
	add(germanAddressRegex, "Karl-Marx-%s 5", capitalized(germanStreetTypes))
	add(germanAddressRegex, "Berliner %s 5", capitalized(germanStreetTypes))
	for _, l := range lines {
		if !mayContainEuropeanAddress(l.re, l.text) {
			t.Errorf("prefilter drops %q", l.text)
		}
		if got := europeanAddressMatches(l.re, l.text); len(got) != 1 || got[0][0] != 0 || got[0][1] != len(l.text) {
			t.Errorf("pattern matches %q at %v, want the whole line", l.text, got)
		}
	}
}

func TestPIIIntegration_EuropeanAddressAfterJSONEscape(t *testing.T) {
	ConfigurePII(*addressOnlyConfig())
	t.Cleanup(resetPIIConfig)

	// Raw JSON text: the n of the \n escape is not part of the street name.
	got := String(`deliver to:\nVia Roma 12\nthanks`)
	want := `deliver to:\n[REDACTED_ADDRESS]\nthanks`
	if got != want {
		t.Errorf("String() = %q, want %q", got, want)
	}

	out, err := JSONLContent(`{"content":"deliver to:\nHauptstraße 12, 10115 Berlin"}`)
	if err != nil {
		t.Fatalf("JSONLContent: %v", err)
	}
	if strings.Contains(out, "Hauptstraße") || !strings.Contains(out, "10115 Berlin") {
		t.Errorf("JSONLContent() = %q, want the street line redacted and the city kept", out)
	}
}
