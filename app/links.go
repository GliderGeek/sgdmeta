// Links to zoek.officielebekendmakingen.nl, exactly as kamerstukken.py makes
// them: all kamerstukken of a dossier, and all handelingen in which it was
// discussed.
package main

import (
	"fmt"
	"strings"
)

const searchBase = "https://zoek.officielebekendmakingen.nl/resultaten"

// kamerstukkenURL lists all kamerstukken of dossier nr, oldest first.
func kamerstukkenURL(nr string) string {
	// The slash in "OCV / UCV" must leave double-encoded (%252f), hence %2f
	// in the source: quote turns it into %252f.
	q := `(c.product-area=="sgd")` +
		`and((dt.creator=="Tweede Kamer der Staten-Generaal")` +
		`or(dt.creator=="Tweede Kamer OCV %2f UCV"))` +
		`and((dt.type=="Kamerstuk")` +
		`and(w.dossiernummer=="` + nr + `"))`
	return searchBase + "?q=" + quote(q) + "&zv=&pg=10&col=Kamerstuk&svel=Datumdocument&svol=Oplopend&hist=1"
}

// handelingenURL lists all handelingen in which dossier nr was discussed.
func handelingenURL(nr string) string {
	q := `(c.product-area=="sgd")` +
		`and((dt.creator=="Tweede Kamer der Staten-Generaal")` +
		`or(dt.creator=="Tweede Kamer OCV %2f UCV"))` +
		`and((dt.type=="Handelingen")` +
		`and(w.behandeldDossier=="` + nr + `"))`
	return searchBase + "?q=" + quote(q) + "&zv=&col=Handelingen&hist=1"
}

// quote percent-encodes everything except letters, digits and _.-~, like
// Python's urllib.parse.quote(s, safe="").
func quote(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9',
			c == '_', c == '.', c == '-', c == '~':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
