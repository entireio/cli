package redact

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// A French street line puts the house number first and the street type after
// it (12 rue de la Paix). Nothing ends the name, so the match runs on over
// the title-case words after it on the same line.
var (
	// frenchStreetTypes are the street types in lowercase. frenchTypeForms
	// also writes each capitalized (12 Rue de la Paix), in capitals (12 RUE DE
	// LA PAIX, the form La Poste asks for on mail) and without its accent
	// (12 allee des Roses).
	frenchStreetTypes = []string{
		"rue", "avenue", "boulevard", "place", "chemin", "allée", "impasse", "quai",
		"route", "cours", "passage", "square", "villa", "cité", "faubourg", "esplanade",
		"promenade", "chaussée", "sentier", "parvis", "montée", "hameau", "rond-point", "ruelle", "voie",
	}
	// frenchStreetAbbreviations are the usual short forms (12 bd Haussmann,
	// 5 av. Foch). Those that are also English (ch, pl, all, sq) count only
	// with their period.
	frenchStreetAbbreviations = []string{
		"bd", "bd.", "bld", "bvd", "av", "av.", "ave", "ave.", "fg", "fbg",
		"rte", "imp", "imp.", "crs", "pl.", "ch.", "all.", "sq.",
	}
	// frenchEnglishTypes are the types that are also English words. See
	// isEnglishTitleLine.
	frenchEnglishTypes = []string{
		"place", "avenue", "ave", "ave.", "boulevard", "route", "passage", "square",
		"villa", "promenade", "esplanade", "impasse",
	}
	// frenchParticles may come before and between the words of a name (rue de
	// la Paix, rue Pierre et Marie Curie).
	frenchParticles = []string{"de", "du", "des", "la", "le", "les", "aux", "au", "sur", "et"}

	// frenchMixedTypes are the types in lowercase and capitalized, which take
	// a title-case name; frenchUpperTypes are in capitals and take a name in
	// capitals. frenchTypeForms holds both, for the prefilter.
	frenchMixedTypes, frenchUpperTypes = frenchTypeCases(slices.Concat(frenchStreetTypes, frenchStreetAbbreviations))
	frenchTypeForms                    = slices.Concat(frenchMixedTypes, frenchUpperTypes)

	frenchUnaccented = strings.NewReplacer("é", "e")
)

const (
	// frenchHouseNumber is the number before the street type, optionally a
	// range, then optionally bis, ter, quater or a letter, and a comma.
	frenchHouseNumber = `\d{1,4}` + euNumberRange +
		`(?:` + euSpaceChar + `?(?i:bis|ter|quater)\b|` + euSpaceChar + `?[A-D]\b|[a-d]\b)?,?`
	// frenchUpperWord is one word of a name in capitals, optionally hyphenated
	// or elided (SAINT-GERMAIN, D'ALÉSIA).
	frenchUpperWord = `(?:[DL]['’])?\p{Lu}[\p{Lu}\p{M}]+(?:-[\p{Lu}\p{M}]+)*`
	// frenchUpperName is a name in capitals; its particles are words in
	// capitals too (RUE DE LA PAIX, RUE DU 8 MAI 1945).
	frenchUpperName = `(?:` + frenchUpperWord + `|` + euDateName + `)(?:` + euSpace + `(?:` + frenchUpperWord + `|` + euDateName + `))*`
)

// frenchAddressRegex: 12 rue de la Paix, 8 bis boulevard Saint-Germain, 12 bd
// Haussmann, 12 RUE DE LA PAIX. Group 2 is a lowercase or capitalized type,
// group 3 a type in capitals.
var frenchAddressRegex = euStreetLine(frenchHouseNumber + euSpace +
	`(?:(` + euAlternation(frenchMixedTypes) + `)` + euSpace + euStreetName(strings.Join(frenchParticles, "|")) +
	`|(` + euAlternation(frenchUpperTypes) + `)` + euSpace + frenchUpperName + `)`)

// frenchTypeCases returns words, and each without its accent, in lowercase
// and capitalized (mixed) and in capitals (upper).
func frenchTypeCases(words []string) (mixed, upper []string) {
	var forms []string
	for _, w := range words {
		forms = append(forms, w)
		if u := frenchUnaccented.Replace(w); u != w {
			forms = append(forms, u)
		}
	}
	for _, f := range forms {
		upper = append(upper, strings.ToUpper(f))
	}
	return slices.Concat(forms, capitalized(forms)), upper
}

// isEnglishTitleLine reports whether m, a match of frenchAddressRegex, reads as
// an English line in Title Case or capitals rather than an address: its type
// is capitalized or in capitals and is also an English word, its name has
// nothing French in it, and the number follows a plain ASCII word that starts
// with a capital (Step 1 Place Your Order, Top 10 Avenue Capital, ERROR 404
// ROUTE NOT FOUND). A type only French uses (Jean Dupont 12 Rue Lecourbe), a
// French name (Mairie 2 Place de l'Hôtel de Ville) or a French word before
// the number (Société Générale 29 Boulevard Haussmann) keeps it an address.
func isEnglishTitleLine(s string, m []int) bool {
	typeStart, typeEnd := m[4], m[5]
	if typeStart < 0 {
		typeStart, typeEnd = m[6], m[7]
	}
	t := s[typeStart:typeEnd]
	if !isASCIIUpper(t[0]) || !slices.Contains(frenchEnglishTypes, strings.ToLower(t)) {
		return false
	}
	if hasFrenchMarker(s[typeEnd:m[3]]) {
		return false
	}
	w := wordBefore(s, m[2])
	r, _ := utf8.DecodeRuneInString(w)
	return w != "" && unicode.IsUpper(r) && isASCII(w)
}

// hasFrenchMarker reports whether a street name holds something an English
// line would not: a particle (de, la, du), an elision (l', d'), a letter
// outside ASCII or a number (rue du 8 Mai).
func hasFrenchMarker(name string) bool {
	return slices.ContainsFunc(strings.FieldsFunc(name, isEuSpace), func(w string) bool {
		return slices.Contains(frenchParticles, strings.ToLower(w)) ||
			strings.ContainsAny(w, "'’0123456789") || !isASCII(w)
	})
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func isASCIIUpper(c byte) bool { return c >= 'A' && c <= 'Z' }
