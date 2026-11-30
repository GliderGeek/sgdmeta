// Export views: what the user composed in the UI, as JSON, turned into SQL.
//
// The browser never sends SQL. A view names fields and operators; only those
// in the whitelists below are accepted, and values always go in as
// parameters. Adding a filter means adding an entry to filterFields.
//
// A view yields one row per document, or one row per dossier (the scenario of
// kamerstukken.py: which dossiers did a minister sign documents in, during a
// period). Either way, the filled-in filters come first as columns, so that
// exports of several searches can be put together.
package main

import (
	"database/sql"
	"database/sql/driver"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"modernc.org/sqlite"
)

// View is one export view. The same definition drives preview and export.
type View struct {
	Rij     string   `json:"rij"` // "document" (default) or "dossier"
	Filters []Filter `json:"filters"`
}

// Filter is one condition; all filters of a view must hold. Filters with an
// empty value are ignored.
type Filter struct {
	Field string `json:"field"`
	Op    string `json:"op"`
	Value string `json:"value"`
}

// column is one output column.
type column struct {
	Key   string  `json:"key"`
	Label string  `json:"label"`
	Link  bool    `json:"link,omitempty"` // value is a URL
	expr  string  // document mode: SQL expression
	width float64 // in Excel character widths
}

// docColumns are the data columns of a row per document.
var docColumns = []column{
	{Key: "identifier", Label: "Identifier", expr: "d.identifier", width: 14},
	{Key: "doctype", Label: "Type", expr: "d.doctype", width: 22},
	{Key: "vergaderjaar", Label: "Vergaderjaar", expr: "d.vergaderjaar", width: 13},
	{Key: "datum", Label: "Datum", expr: "d.datum", width: 12},
	{Key: "title", Label: "Titel", expr: "d.title", width: 80},
	{Key: "dossiernummer", Label: "Dossiernummer", expr: "d.dossiernummer", width: 15},
	{Key: "preferred_url", Label: "URL", expr: "d.preferred_url", width: 50, Link: true},
}

// dossierColumns are the data columns of a row per dossier (as kamerstukken.py).
var dossierColumns = []column{
	{Key: "dossiernummer", Label: "Dossiernummer", width: 16},
	{Key: "title", Label: "Titel dossier", width: 100},
	{Key: "kamerstukken", Label: "Link naar kamerstukken", width: 60, Link: true},
	{Key: "handelingen", Label: "Link naar handelingen", width: 60, Link: true},
}

// filterField describes a field the UI may filter on.
type filterField struct {
	expr string
	ops  []string
}

var filterFields = map[string]filterField{
	"doctype":       {"d.doctype", []string{"eq"}},
	"kamer":         {"d.creator", []string{"in"}},
	"datum":         {"d.datum", []string{"gte", "lte"}},
	"ondertekenaar": {"", []string{"woorden"}},
}

var operators = map[string]string{
	"eq":  "%s = ?",
	"gte": "%s >= ?",
	"lte": "%s <= ?",
	"in":  "%s IN (%s)", // the creators of a Kamer, see kamers
	// The name of a signatory contains these words (see words()).
	"woorden": "EXISTS (SELECT 1 FROM ondertekening o WHERE o.identifier = d.identifier" +
		" AND instr(sgd_woorden(o.naam), ?) > 0)",
}

// searchColumns are the filters that become columns, in this order.
var searchColumns = []struct {
	field, op, label string
	width            float64
}{
	{"ondertekenaar", "woorden", "Ondertekenaar", 25},
	{"datum", "gte", "Startdatum", 14},
	{"datum", "lte", "Einddatum", 14},
	{"doctype", "eq", "Documenttype", 22},
	{"kamer", "in", "Kamer", 22},
}

// kamers groups document creators the way zoek.officielebekendmakingen.nl
// does under "Publicerende organisatie(s)". The 402 documents of the
// "Staten-Generaal" of 1814-1815, before the split into two chambers, are in
// none of them, as on the site.
var kamers = []struct {
	name     string
	creators []string
}{
	{"Tweede Kamer", []string{"Tweede Kamer der Staten-Generaal", "Tweede Kamer OCV / UCV"}},
	{"Eerste Kamer", []string{"Eerste Kamer der Staten-Generaal"}},
	{"Verenigde Vergadering", []string{"Verenigde Vergadering der Staten-Generaal"}},
}

// kamerCreators returns the creators of one or more Kamers, given as a
// comma-separated list ("Tweede Kamer, Eerste Kamer"); nil if a name is
// unknown.
func kamerCreators(list string) []string {
	var out []string
	for _, name := range strings.Split(list, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		found := false
		for _, k := range kamers {
			if k.name == name {
				out = append(out, k.creators...)
				found = true
			}
		}
		if !found {
			return nil
		}
	}
	return out
}

var dateRE = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

func init() {
	// SQL access to the normalisations below, for every connection.
	must := func(err error) {
		if err != nil {
			panic(err)
		}
	}
	must(sqlite.RegisterDeterministicScalarFunction("sgd_woorden", 1,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			s, _ := args[0].(string)
			return words(s), nil
		}))
	must(sqlite.RegisterDeterministicScalarFunction("sgd_dossier", 1,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			s, _ := args[0].(string)
			if b := dossierBase(s); b != "" {
				return b, nil
			}
			return nil, nil
		}))
}

// words normalises a name for matching on whole words: lower case, anything
// but letters and digits becomes a space, with one space around every word.
// " de graaf " is then found in " l de graaf " but not in " d de graaff nauta ".
func words(s string) string {
	f := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	if len(f) == 0 {
		return ""
	}
	return " " + strings.Join(f, " ") + " "
}

// dossierBase is the dossier number up to the first space, as
// kamerstukken.py groups them: "23400 XV" and "23400 XVI" are both "23400".
// "" when there is no number.
func dossierBase(s string) string {
	f := strings.Fields(s)
	if len(f) == 0 || strings.EqualFold(strings.TrimSpace(s), "zonder nummer") {
		return ""
	}
	return f[0]
}

func (v View) perDossier() bool { return v.Rij == "dossier" }

// active returns the filters that count: known, allowed and not empty.
func (v View) active() ([]Filter, error) {
	var out []Filter
	for _, f := range v.Filters {
		field, ok := filterFields[f.Field]
		if !ok {
			return nil, fmt.Errorf("onbekend filterveld %q", f.Field)
		}
		allowed := false
		for _, op := range field.ops {
			allowed = allowed || op == f.Op
		}
		if !allowed {
			return nil, fmt.Errorf("filter %q ondersteunt %q niet", f.Field, f.Op)
		}
		f.Value = strings.TrimSpace(f.Value)
		if f.Value == "" || (f.Op == "woorden" && words(f.Value) == "") {
			continue
		}
		if f.Op == "in" && kamerCreators(f.Value) == nil {
			return nil, fmt.Errorf("onbekende Kamer in %q", f.Value)
		}
		if f.Field == "datum" && !dateRE.MatchString(f.Value) {
			return nil, fmt.Errorf("ongeldige datum %q (verwacht jjjj-mm-dd)", f.Value)
		}
		out = append(out, f)
	}
	return out, nil
}

// where returns the WHERE clause (possibly empty) and its arguments.
func (v View) where() (string, []any, error) {
	filters, err := v.active()
	if err != nil {
		return "", nil, err
	}
	var conds []string
	var args []any
	for _, f := range filters {
		if f.Op == "woorden" {
			conds = append(conds, operators[f.Op])
			args = append(args, words(f.Value))
			continue
		}
		if f.Op == "in" {
			cs := kamerCreators(f.Value)
			marks := strings.TrimSuffix(strings.Repeat("?, ", len(cs)), ", ")
			conds = append(conds, fmt.Sprintf(operators[f.Op], filterFields[f.Field].expr, marks))
			for _, c := range cs {
				args = append(args, c)
			}
			continue
		}
		conds = append(conds, fmt.Sprintf(operators[f.Op], filterFields[f.Field].expr))
		args = append(args, f.Value)
	}
	if v.perDossier() {
		conds = append(conds, "sgd_dossier(d.dossiernummer) IS NOT NULL")
	}
	if len(conds) == 0 {
		return "", nil, nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args, nil
}

// search returns the columns and values of the filled-in filters.
func (v View) search() ([]column, []string) {
	filters, _ := v.active()
	var cols []column
	var vals []string
	for _, sc := range searchColumns {
		for _, f := range filters {
			if f.Field == sc.field && f.Op == sc.op {
				cols = append(cols, column{Key: "zoek_" + sc.label, Label: sc.label, width: sc.width})
				vals = append(vals, f.Value)
				break
			}
		}
	}
	return cols, vals
}

// columns are all output columns of the view.
func (v View) columns() []column {
	cols, _ := v.search()
	if v.perDossier() {
		return append(cols, dossierColumns...)
	}
	return append(cols, docColumns...)
}

func (v View) count(db *sql.DB) (int64, error) {
	where, args, err := v.where()
	if err != nil {
		return 0, err
	}
	q := "SELECT COUNT(*) FROM document d" + where
	if v.perDossier() {
		q = "SELECT COUNT(DISTINCT sgd_dossier(d.dossiernummer)) FROM document d" + where
	}
	var n int64
	err = db.QueryRow(q, args...).Scan(&n)
	return n, err
}

// eachRow runs the view and calls fn for every row, as strings ("" for
// NULL), in the order of columns(). limit <= 0 means all rows.
func (v View) eachRow(db *sql.DB, limit int, fn func([]string) error) error {
	if v.perDossier() {
		return v.eachDossier(db, limit, fn)
	}
	where, args, err := v.where()
	if err != nil {
		return err
	}
	exprs := make([]string, len(docColumns))
	for i, c := range docColumns {
		exprs[i] = c.expr
	}
	q := "SELECT " + strings.Join(exprs, ", ") + " FROM document d" + where +
		" ORDER BY d.vergaderjaar, d.datum, d.identifier"
	if limit > 0 {
		q += fmt.Sprintf(" LIMIT %d", limit)
	}
	rows, err := db.Query(q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	_, search := v.search()
	vals := make([]sql.NullString, len(docColumns))
	ptrs := make([]any, len(docColumns))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		rec := append([]string{}, search...)
		for _, v := range vals {
			rec = append(rec, v.String)
		}
		if err := fn(rec); err != nil {
			return err
		}
	}
	return rows.Err()
}

// eachDossier groups the selected documents per dossier. The title of a
// dossier is the one most of its selected documents carry (ties: the
// earliest), up to the first semicolon: after it comes what the document
// itself is, e.g. "…; Memorie van toelichting".
func (v View) eachDossier(db *sql.DB, limit int, fn func([]string) error) error {
	where, args, err := v.where()
	if err != nil {
		return err
	}
	rows, err := db.Query(`SELECT sgd_dossier(d.dossiernummer), COALESCE(d.datum, ''), COALESCE(d.title, '')
		FROM document d`+where+` ORDER BY d.datum, d.identifier`, args...)
	if err != nil {
		return err
	}
	type dossier struct {
		counts map[string]int
		order  []string // titles, earliest first
	}
	byNr := map[string]*dossier{}
	for rows.Next() {
		var nr, datum, title string
		if err := rows.Scan(&nr, &datum, &title); err != nil {
			rows.Close()
			return err
		}
		title = strings.TrimSpace(strings.SplitN(title, ";", 2)[0])
		d := byNr[nr]
		if d == nil {
			d = &dossier{counts: map[string]int{}}
			byNr[nr] = d
		}
		if d.counts[title] == 0 {
			d.order = append(d.order, title)
		}
		d.counts[title]++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	nrs := make([]string, 0, len(byNr))
	for nr := range byNr {
		nrs = append(nrs, nr)
	}
	sort.Slice(nrs, func(i, j int) bool { return dossierLess(nrs[i], nrs[j]) })
	if limit > 0 && len(nrs) > limit {
		nrs = nrs[:limit]
	}
	_, search := v.search()
	for _, nr := range nrs {
		d := byNr[nr]
		best := d.order[0]
		for _, t := range d.order[1:] {
			if d.counts[t] > d.counts[best] {
				best = t
			}
		}
		rec := append(append([]string{}, search...), nr, best, kamerstukkenURL(nr), handelingenURL(nr))
		if err := fn(rec); err != nil {
			return err
		}
	}
	return nil
}

// dossierLess orders dossier numbers numerically where they are numbers.
func dossierLess(a, b string) bool {
	na, ea := strconv.Atoi(a)
	nb, eb := strconv.Atoi(b)
	switch {
	case ea == nil && eb == nil:
		return na < nb
	case ea == nil:
		return true
	case eb == nil:
		return false
	}
	return a < b
}

// matchingNames lists the signatory names that match value, within the other
// filters of v, most frequent first.
func (v View) matchingNames(db *sql.DB, value string, limit int) ([]option, error) {
	w := words(value)
	if w == "" {
		return []option{}, nil
	}
	other := View{}
	for _, f := range v.Filters {
		if f.Field != "ondertekenaar" {
			other.Filters = append(other.Filters, f)
		}
	}
	where, args, err := other.where()
	if err != nil {
		return nil, err
	}
	join := " WHERE "
	if where != "" {
		join = " AND "
	}
	q := "SELECT o.naam, COUNT(*) FROM ondertekening o JOIN document d ON d.identifier = o.identifier" +
		where + join + "instr(sgd_woorden(o.naam), ?) > 0 GROUP BY o.naam ORDER BY 2 DESC, 1 LIMIT ?"
	rows, err := db.Query(q, append(args, w, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []option{}
	for rows.Next() {
		var o option
		if err := rows.Scan(&o.Value, &o.Count); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}
