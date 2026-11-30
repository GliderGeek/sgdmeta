// Export views: what the user composed in the UI, as JSON, turned into SQL.
//
// The browser never sends SQL. A view names fields and operators; only those
// in filterFields are accepted, and values always go in as parameters.
//
// As on zoek.officielebekendmakingen.nl, the filters depend on the document
// type: a view is about one type (or all), and filters of other types are
// ignored. Kamerstukken and Handelingen can also give one row per dossier
// (the scenario of kamerstukken.py: in which dossiers did a minister sign
// documents, during a period). The filled-in filters come first as columns,
// so that exports of several searches can be put together.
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

// Document types with their own filters.
const (
	typeHandelingen = "Handelingen"
	typeKamerstuk   = "Kamerstuk"
	typeKamervragen = "Kamervragen (Aanhangsel)"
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

// queryCtx tells a condition how the query is built.
type queryCtx struct {
	doctype string
	// joined: the query joins behandeld_dossier as b (Handelingen per dossier),
	// so a dossier filter applies to that row.
	joined bool
}

// filterField describes a field the UI may filter on.
type filterField struct {
	ops      []string
	types    []string // document types it applies to; nil: all
	validate func(value string) error
	cond     func(op, value string, ctx queryCtx) (string, []any)
}

var (
	dateRE    = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	numberRE  = regexp.MustCompile(`^\d+$`)
	dossierRE = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z .-]*$`)
	yearRE    = regexp.MustCompile(`^\d{4}[0-9A-Za-z-]*$`)
)

func mustMatch(re *regexp.Regexp, what string) func(string) error {
	return func(v string) error {
		if !re.MatchString(v) {
			return fmt.Errorf("ongeldig(e) %s %q", what, v)
		}
		return nil
	}
}

// compare makes "expr >= ?" or "expr <= ?".
func compare(expr string) func(op, v string, _ queryCtx) (string, []any) {
	return func(op, v string, _ queryCtx) (string, []any) {
		if op == "gte" {
			return expr + " >= ?", []any{v}
		}
		return expr + " <= ?", []any{v}
	}
}

// nameWords: some name in table (ondertekening, spreker) contains these words.
func nameWords(table string) func(op, v string, _ queryCtx) (string, []any) {
	return func(_, v string, _ queryCtx) (string, []any) {
		return "EXISTS (SELECT 1 FROM " + table + " n WHERE n.identifier = d.identifier" +
			" AND instr(sgd_woorden(n.naam), ?) > 0)", []any{words(v)}
	}
}

var filterFields = map[string]filterField{
	"doctype": {ops: []string{"eq"},
		cond: func(_, v string, _ queryCtx) (string, []any) { return "d.doctype = ?", []any{v} }},
	"kamer": {ops: []string{"in"},
		validate: func(v string) error {
			if kamerCreators(v) == nil {
				return fmt.Errorf("onbekende Kamer in %q", v)
			}
			return nil
		},
		cond: func(_, v string, _ queryCtx) (string, []any) {
			var args []any
			for _, c := range kamerCreators(v) {
				args = append(args, c)
			}
			return "d.creator IN (" + strings.TrimSuffix(strings.Repeat("?, ", len(args)), ", ") + ")", args
		}},
	"vergaderjaar": {ops: []string{"gte", "lte"}, validate: mustMatch(yearRE, "vergaderjaar"),
		cond: compare("d.vergaderjaar")},
	"datum": {ops: []string{"gte", "lte"}, validate: mustMatch(dateRE, "datum (verwacht jjjj-mm-dd)"),
		cond: compare("d.datum")},

	// Kamerstukken and Handelingen: the dossier number as typed, or its base
	// ("23400" also finds "23400 XV").
	"dossier": {ops: []string{"eq"}, types: []string{typeKamerstuk, typeHandelingen},
		validate: mustMatch(dossierRE, "dossiernummer"),
		cond: func(_, v string, ctx queryCtx) (string, []any) {
			match := func(expr string) string { return "(" + expr + " = ? OR " + expr + " LIKE ? || ' %')" }
			switch {
			case ctx.doctype != typeHandelingen:
				return match("d.dossiernummer"), []any{v, v}
			case ctx.joined:
				return match("b.nummer"), []any{v, v}
			default:
				return "EXISTS (SELECT 1 FROM behandeld_dossier b2 WHERE b2.identifier = d.identifier AND " +
					match("b2.nummer") + ")", []any{v, v}
			}
		}},

	// Kamerstukken.
	"ondernummer": {ops: []string{"eq"}, types: []string{typeKamerstuk},
		cond: func(_, v string, _ queryCtx) (string, []any) { return "d.ondernummer = ?", []any{v} }},
	"ondertekenaar": {ops: []string{"woorden"}, types: []string{typeKamerstuk},
		cond: nameWords("ondertekening")},

	// Handelingen.
	"spreker": {ops: []string{"woorden"}, types: []string{typeHandelingen},
		cond: nameWords("spreker")},
	// Pages: the document overlaps the range.
	"pagina": {ops: []string{"gte", "lte"}, types: []string{typeHandelingen},
		validate: mustMatch(numberRE, "paginanummer"),
		cond: func(op, v string, _ queryCtx) (string, []any) {
			n, _ := strconv.Atoi(v)
			if op == "gte" {
				return "d.startpagina + COALESCE(d.aantalpaginas, 1) - 1 >= ?", []any{n}
			}
			return "d.startpagina <= ?", []any{n}
		}},

	// Kamervragen: the number is only in the title ("Aanhangsel … nummer 74").
	"aanhangsel": {ops: []string{"eq"}, types: []string{typeKamervragen},
		validate: mustMatch(numberRE, "aanhangselnummer"),
		cond:     func(_, v string, _ queryCtx) (string, []any) { return "d.title LIKE ?", []any{"% nummer " + v} }},
}

// searchColumns are the filters that become columns, in this order.
var searchColumns = []struct {
	field, op, label string
	width            float64
}{
	{"ondertekenaar", "woorden", "Ondertekenaar", 25},
	{"spreker", "woorden", "Spreker", 25},
	{"datum", "gte", "Startdatum", 14},
	{"datum", "lte", "Einddatum", 14},
	{"doctype", "eq", "Documenttype", 22},
	{"kamer", "in", "Kamer", 22},
	{"vergaderjaar", "gte", "Vergaderjaar van", 16},
	{"vergaderjaar", "lte", "Vergaderjaar t/m", 16},
	{"dossier", "eq", "Gezocht dossier", 16},
	{"ondernummer", "eq", "Ondernummer", 13},
	{"aanhangsel", "eq", "Aanhangselnummer", 17},
	{"pagina", "gte", "Pagina van", 11},
	{"pagina", "lte", "Pagina t/m", 11},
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

// doctype is the document type the view is about ("" for all).
func (v View) doctype() string {
	for _, f := range v.Filters {
		if f.Field == "doctype" && f.Op == "eq" {
			return strings.TrimSpace(f.Value)
		}
	}
	return ""
}

// perDossier: one row per dossier, which Kamerstukken and Handelingen have.
func (v View) perDossier() bool {
	t := v.doctype()
	return v.Rij == "dossier" && (t == typeKamerstuk || t == typeHandelingen)
}

// joined: Handelingen per dossier, through behandeld_dossier b.
func (v View) joined() bool { return v.perDossier() && v.doctype() == typeHandelingen }

// active returns the filters that count: known, allowed, not empty and for
// the document type of the view.
func (v View) active() ([]Filter, error) {
	doctype := v.doctype()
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
		if field.types != nil {
			applies := false
			for _, t := range field.types {
				applies = applies || t == doctype
			}
			if !applies {
				continue
			}
		}
		f.Value = strings.TrimSpace(f.Value)
		if f.Value == "" || (f.Op == "woorden" && words(f.Value) == "") {
			continue
		}
		if field.validate != nil {
			if err := field.validate(f.Value); err != nil {
				return nil, err
			}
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
	ctx := queryCtx{doctype: v.doctype(), joined: v.joined()}
	var conds []string
	var args []any
	for _, f := range filters {
		c, a := filterFields[f.Field].cond(f.Op, f.Value, ctx)
		conds = append(conds, c)
		args = append(args, a...)
	}
	switch {
	case v.joined():
		conds = append(conds, "sgd_dossier(b.nummer) IS NOT NULL")
	case v.perDossier():
		conds = append(conds, "sgd_dossier(d.dossiernummer) IS NOT NULL")
	}
	if len(conds) == 0 {
		return "", nil, nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args, nil
}

// from is the FROM clause the conditions of where() expect.
func (v View) from() string {
	if v.joined() {
		return " FROM document d JOIN behandeld_dossier b ON b.identifier = d.identifier"
	}
	return " FROM document d"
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

// dossierExpr is the dossier (base) of a row in dossier mode.
func (v View) dossierExpr() string {
	if v.joined() {
		return "sgd_dossier(b.nummer)"
	}
	return "sgd_dossier(d.dossiernummer)"
}

func (v View) count(db *sql.DB) (int64, error) {
	where, args, err := v.where()
	if err != nil {
		return 0, err
	}
	q := "SELECT COUNT(*)" + v.from() + where
	if v.perDossier() {
		q = "SELECT COUNT(DISTINCT " + v.dossierExpr() + ")" + v.from() + where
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
	q := "SELECT " + strings.Join(exprs, ", ") + v.from() + where +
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

// titleCounter picks the title of a dossier: the one most of its documents
// carry (ties: the earliest), up to the first semicolon. After it comes what
// the document itself is, e.g. "…; Memorie van toelichting".
type titleCounter struct {
	counts map[string]int
	order  []string // titles, earliest first
}

func (tc *titleCounter) add(title string) {
	title = strings.TrimSpace(strings.SplitN(title, ";", 2)[0])
	if tc.counts == nil {
		tc.counts = map[string]int{}
	}
	if tc.counts[title] == 0 {
		tc.order = append(tc.order, title)
	}
	tc.counts[title]++
}

func (tc *titleCounter) best() string {
	if len(tc.order) == 0 {
		return ""
	}
	best := tc.order[0]
	for _, t := range tc.order[1:] {
		if tc.counts[t] > tc.counts[best] {
			best = t
		}
	}
	return best
}

// eachDossier groups the selected documents per dossier. For kamerstukken
// the title comes from the selected documents themselves; handelingen carry
// no dossier title, so there it comes from the kamerstukken of the dossier.
func (v View) eachDossier(db *sql.DB, limit int, fn func([]string) error) error {
	where, args, err := v.where()
	if err != nil {
		return err
	}
	rows, err := db.Query("SELECT "+v.dossierExpr()+", COALESCE(d.title, '')"+v.from()+where+
		" ORDER BY d.datum, d.identifier", args...)
	if err != nil {
		return err
	}
	titles := map[string]*titleCounter{}
	for rows.Next() {
		var nr, title string
		if err := rows.Scan(&nr, &title); err != nil {
			rows.Close()
			return err
		}
		tc := titles[nr]
		if tc == nil {
			tc = &titleCounter{}
			titles[nr] = tc
		}
		if !v.joined() {
			tc.add(title)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	nrs := make([]string, 0, len(titles))
	for nr := range titles {
		nrs = append(nrs, nr)
	}
	sort.Slice(nrs, func(i, j int) bool { return dossierLess(nrs[i], nrs[j]) })
	if limit > 0 && len(nrs) > limit {
		nrs = nrs[:limit]
	}
	if v.joined() {
		if err := kamerstukTitles(db, nrs, titles); err != nil {
			return err
		}
	}
	_, search := v.search()
	for _, nr := range nrs {
		rec := append(append([]string{}, search...), nr, titles[nr].best(), kamerstukkenURL(nr), handelingenURL(nr))
		if err := fn(rec); err != nil {
			return err
		}
	}
	return nil
}

// kamerstukTitles counts the titles of all kamerstukken of the dossiers nrs.
func kamerstukTitles(db *sql.DB, nrs []string, titles map[string]*titleCounter) error {
	// "nr" itself and "nr <chapter>": a range on the dossiernummer index.
	stmt, err := db.Prepare(`SELECT COALESCE(title, '') FROM document
		WHERE doctype = 'Kamerstuk' AND (dossiernummer = ? OR (dossiernummer >= ? AND dossiernummer < ?))
		ORDER BY datum, identifier`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, nr := range nrs {
		rows, err := stmt.Query(nr, nr+" ", nr+"!")
		if err != nil {
			return err
		}
		for rows.Next() {
			var t string
			if err := rows.Scan(&t); err != nil {
				rows.Close()
				return err
			}
			titles[nr].add(t)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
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

// nameTables are the name fields of matchingNames.
var nameTables = map[string]string{"ondertekenaar": "ondertekening", "spreker": "spreker"}

// matchingNames lists the names in field (ondertekenaar, spreker) that match
// value, within the other filters of v, most frequent first.
func (v View) matchingNames(db *sql.DB, field, value string, limit int) ([]option, error) {
	table, ok := nameTables[field]
	if !ok {
		return nil, fmt.Errorf("onbekend naamveld %q", field)
	}
	w := words(value)
	if w == "" {
		return []option{}, nil
	}
	other := View{}
	for _, f := range v.Filters {
		if f.Field != field {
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
	q := "SELECT n.naam, COUNT(*) FROM " + table + " n JOIN document d ON d.identifier = n.identifier" +
		where + join + "instr(sgd_woorden(n.naam), ?) > 0 GROUP BY n.naam ORDER BY 2 DESC, 1 LIMIT ?"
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
