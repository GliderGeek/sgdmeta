package main

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xuri/excelize/v2"
)

// fixtureDB writes a small database with the harvester's tables and
// returns its path.
func fixtureDB(t *testing.T, userVersion int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), dbFileName)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stmts := []string{
		`CREATE TABLE document (identifier TEXT PRIMARY KEY, doctype TEXT, title TEXT,
			vergaderjaar TEXT, datum TEXT, dossiernummer TEXT, preferred_url TEXT)`,
		`CREATE TABLE spreker (identifier TEXT, naam TEXT)`,
		`CREATE TABLE sprekers_dekking (doctype TEXT, vergaderjaar TEXT, documenten INT, met_sprekers INT)`,
		`INSERT INTO document VALUES
			('h-1', 'Handelingen', 'Vergadering', '1980-1981', '1980-10-01', NULL, 'https://x/h-1'),
			('k-1', 'Kamerstuk', 'Wet op iets', '1979-1980', '1980-01-02', '9952', 'https://x/k-1'),
			('k-2', 'Kamerstuk', 'Wet, met "aanhalingstekens"; en puntkomma', '1981-1982', NULL, '9952', NULL)`,
		fmt.Sprintf("PRAGMA user_version = %d", userVersion),
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func mustOpen(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, info, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.OK || info.Documents != 3 || info.Schema != 1 {
		t.Fatalf("info = %+v", info)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// ---------------------------------------------------------------- db

func TestOpenDB(t *testing.T) {
	mustOpen(t, fixtureDB(t, 0)) // first Zenodo release: no version, tables present
	mustOpen(t, fixtureDB(t, 1))

	newer := fixtureDB(t, maxSchema+1)
	if _, info, err := openDB(newer); err == nil || !strings.Contains(info.Problem, "nieuwer") {
		t.Errorf("newer schema: err=%v info=%+v", err, info)
	}

	junk := filepath.Join(t.TempDir(), "junk.sqlite3")
	os.WriteFile(junk, []byte("geen database"), 0o644)
	if _, _, err := openDB(junk); err == nil {
		t.Error("junk file accepted")
	}

	if _, info, err := openDB(filepath.Join(t.TempDir(), "nope.sqlite3")); err == nil || info.Problem != "Bestand niet gevonden." {
		t.Errorf("missing file: err=%v info=%+v", err, info)
	}
}

func TestReadOnlyDSNKeepsFileUntouched(t *testing.T) {
	path := fixtureDB(t, 1)
	db := mustOpen(t, path)
	if _, err := db.Exec("DELETE FROM document"); err == nil {
		t.Fatal("write succeeded on a read-only database")
	}
	if _, err := os.Stat(path + "-wal"); err == nil {
		t.Error("opening created a -wal file")
	}
}

func TestDoctypes(t *testing.T) {
	got, err := distinctCounts(mustOpen(t, fixtureDB(t, 1)), "doctype")
	if err != nil {
		t.Fatal(err)
	}
	want := []option{{"Kamerstuk", 2}, {"Handelingen", 1}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestSuggestsDownloads(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // Windows
	os.MkdirAll(filepath.Join(home, "Downloads"), 0o755)
	src, _ := os.ReadFile(fixtureDB(t, 1))
	os.WriteFile(filepath.Join(home, "Downloads", dbFileName), src, 0o644)

	want := filepath.Join(home, "Downloads", dbFileName)
	s := &server{}
	info := s.useDB("", true)
	if info.OK || suggestion(info) != want {
		t.Errorf("nothing chosen: info = %+v, suggestion = %q", info, suggestion(info))
	}
	info = s.useDB(want, true)
	if !info.OK || suggestion(info) != "" {
		t.Errorf("Downloads chosen: info = %+v, suggestion = %q", info, suggestion(info))
	}
	s.db.Close()
}

// ---------------------------------------------------------------- query

func TestViewWhere(t *testing.T) {
	where, args, err := View{}.where()
	if err != nil || where != "" || args != nil {
		t.Errorf("empty view: %q %v %v", where, args, err)
	}

	where, args, err = View{Filters: []Filter{{"doctype", "eq", "Kamerstuk"}}}.where()
	if err != nil || where != " WHERE d.doctype = ?" || fmt.Sprint(args) != "[Kamerstuk]" {
		t.Errorf("doctype: %q %v %v", where, args, err)
	}

	for _, f := range []Filter{
		{"title; DROP TABLE document", "eq", "x"}, // unknown field
		{"doctype", "like", "x"},                  // unsupported operator
	} {
		if _, _, err := (View{Filters: []Filter{f}}).where(); err == nil {
			t.Errorf("accepted %+v", f)
		}
	}
}

func TestViewRows(t *testing.T) {
	db := mustOpen(t, fixtureDB(t, 1))
	v := View{Filters: []Filter{{"doctype", "eq", "Kamerstuk"}}}
	n, err := v.count(db)
	if err != nil || n != 2 {
		t.Fatalf("count = %d, %v", n, err)
	}
	var ids []string
	// The filled-in filter comes first as a column, then the document.
	err = v.eachRow(db, 0, func(rec []string) error {
		if rec[0] != "Kamerstuk" {
			t.Errorf("search column = %q", rec[0])
		}
		ids = append(ids, rec[1])
		return nil
	})
	if err != nil || fmt.Sprint(ids) != "[k-1 k-2]" { // ordered by vergaderjaar
		t.Errorf("rows = %v, %v", ids, err)
	}
}

// dossierDB has kamerstukken of two ministers with similar names, in
// dossiers with and without chapters.
func dossierDB(t *testing.T) *sql.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), dbFileName)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	stmts := []string{
		`CREATE TABLE document (identifier TEXT PRIMARY KEY, doctype TEXT, title TEXT, creator TEXT,
			vergaderjaar TEXT, datum TEXT, dossiernummer TEXT, ondernummer TEXT, preferred_url TEXT,
			startpagina INTEGER, aantalpaginas INTEGER)`,
		`CREATE TABLE spreker (identifier TEXT, naam TEXT)`,
		`CREATE TABLE ondertekening (identifier TEXT, naam TEXT)`,
		`CREATE TABLE behandeld_dossier (identifier TEXT, nummer TEXT)`,
		`INSERT INTO document (identifier, doctype, title, creator, vergaderjaar, datum, startpagina, aantalpaginas) VALUES
			('h1', 'Handelingen', 'Handelingen 1 oktober 1993', 'Tweede Kamer der Staten-Generaal', '1993-1994', '1993-10-01', 100, 20),
			('h2', 'Handelingen', 'Handelingen 1 november 1993', 'Tweede Kamer der Staten-Generaal', '1993-1994', '1993-11-01', 300, 10),
			('q1', 'Kamervragen (Aanhangsel)', 'Aanhangsel Tweede Kamer 1993-1994 nummer 74', 'Tweede Kamer der Staten-Generaal', '1993-1994', '1993-10-05', 1, 1),
			('q2', 'Kamervragen (Aanhangsel)', 'Aanhangsel Tweede Kamer 1993-1994 nummer 174', 'Tweede Kamer der Staten-Generaal', '1993-1994', '1993-10-06', 2, 1)`,
		`INSERT INTO spreker VALUES ('h1', 'Wallage'), ('h1', 'De Vries'), ('h2', 'Ter Veld')`,
		`INSERT INTO behandeld_dossier VALUES ('h1', '23400 XV'), ('h1', '23141'), ('h2', '23400 XVI')`,
		`CREATE TABLE sprekers_dekking (doctype TEXT, vergaderjaar TEXT, documenten INT, met_sprekers INT)`,
		`INSERT INTO document (identifier, doctype, title, creator, datum, dossiernummer) VALUES
			('a1', 'Kamerstuk', 'Begroting XV 1994; Memorie van toelichting', 'Tweede Kamer der Staten-Generaal', '1993-09-21', '23400 XV'),
			('a2', 'Kamerstuk', 'Begroting XVI 1994; Nota', 'Tweede Kamer der Staten-Generaal', '1993-09-22', '23400 XVI'),
			('a3', 'Kamerstuk', 'Begroting XV 1994; Brief', 'Tweede Kamer der Staten-Generaal', '1993-12-01', '23400 XV'),
			('b1', 'Kamerstuk', 'Wet op iets', 'Tweede Kamer der Staten-Generaal', '1983-01-01', '17900'),
			('b2', 'Kamerstuk', 'Wet op iets anders', 'Tweede Kamer der Staten-Generaal', '1989-11-11', '9952'),
			('b3', 'Kamerstuk', 'Te laat', 'Tweede Kamer der Staten-Generaal', '1989-11-12', '9953'),
			('b4', 'Kamerstuk', 'Zonder dossier', 'Tweede Kamer der Staten-Generaal', '1984-01-01', NULL),
			('b5', 'Kamerstuk', 'Eerste Kamer', 'Eerste Kamer der Staten-Generaal', '1984-01-01', '17901'),
			('c1', 'Kamerstuk', 'Andere minister', 'Tweede Kamer der Staten-Generaal', '1984-01-01', '17902')`,
		`INSERT INTO ondertekening VALUES
			('a1', 'B. de Vries'), ('a2', 'B. de Vries'), ('a3', 'DE VRIES'),
			('b1', 'L. de Graaf'), ('b2', 'mede namens de Minister, L. de Graaf'),
			('b3', 'L. de Graaf'), ('b4', 'L. de Graaf'), ('b5', 'L. de Graaf'),
			('c1', 'D.Y.W. de Graaff-Nauta')`,
		"PRAGMA user_version = 1",
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	ro, _, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ro.Close() })
	return ro
}

func collect(t *testing.T, db *sql.DB, v View) [][]string {
	t.Helper()
	var out [][]string
	if err := v.eachRow(db, 0, func(rec []string) error { out = append(out, rec); return nil }); err != nil {
		t.Fatal(err)
	}
	n, err := v.count(db)
	if err != nil || n != int64(len(out)) {
		t.Errorf("count = %d (%v), rows = %d", n, err, len(out))
	}
	return out
}

func TestWords(t *testing.T) {
	for in, want := range map[string]string{
		"L. de Graaf":            " l de graaf ",
		"D.Y.W. de Graaff-Nauta": " d y w de graaff nauta ",
		"  DE  Koning (B.P.)":    " de koning b p ",
		"Ter Veld":               " ter veld ",
		"...":                    "",
	} {
		if got := words(in); got != want {
			t.Errorf("words(%q) = %q, want %q", in, got, want)
		}
	}
}

// The scenario of kamerstukken.py: dossiers of kamerstukken of the Tweede
// Kamer that a minister signed in a period.
func TestDossierScenario(t *testing.T) {
	db := dossierDB(t)
	v := View{Rij: "dossier", Filters: []Filter{
		{"doctype", "eq", "Kamerstuk"},
		{"kamer", "in", "Tweede Kamer"},
		{"datum", "gte", "1982-11-01"},
		{"datum", "lte", "1989-11-11"},
		{"ondertekenaar", "woorden", "de graaf"},
	}}
	rows := collect(t, db, v)
	// Not 9953 (after the period), not the document without dossier, not
	// the Eerste Kamer, not de Graaff-Nauta; 9952 before 17900 (numeric).
	var got []string
	for _, r := range rows {
		got = append(got, r[5])
	}
	if fmt.Sprint(got) != "[9952 17900]" {
		t.Errorf("dossiers = %v", got)
	}
	cols := v.columns()
	var labels []string
	for _, c := range cols {
		labels = append(labels, c.Label)
	}
	want := "[Ondertekenaar Startdatum Einddatum Documenttype Kamer Dossiernummer Titel dossier " +
		"Link naar kamerstukken Link naar handelingen]"
	if fmt.Sprint(labels) != want {
		t.Errorf("columns = %v", labels)
	}
	if r := rows[0]; r[0] != "de graaf" || r[1] != "1982-11-01" || r[2] != "1989-11-11" || r[6] != "Wet op iets anders" {
		t.Errorf("row = %v", r)
	}
}

func TestDossierGroupsChaptersAndPicksTitle(t *testing.T) {
	db := dossierDB(t)
	v := View{Rij: "dossier", Filters: []Filter{{"doctype", "eq", "Kamerstuk"}, {"ondertekenaar", "woorden", "DE VRIES"}}}
	rows := collect(t, db, v)
	if len(rows) != 1 {
		t.Fatalf("rows = %v", rows)
	}
	// One row for 23400 XV and XVI; the title most documents carry, up to ";".
	if r := rows[0]; r[2] != "23400" || r[3] != "Begroting XV 1994" {
		t.Errorf("row = %v", r)
	}
	if cols := v.columns(); len(cols) != 6 || cols[0].Label != "Ondertekenaar" || cols[1].Label != "Documenttype" {
		t.Errorf("only filled-in filters become columns: %v", cols)
	}
}

func TestDateFilter(t *testing.T) {
	db := dossierDB(t)
	v := View{Filters: []Filter{{"datum", "gte", "1989-11-11"}, {"datum", "lte", "1989-11-12"}}}
	if rows := collect(t, db, v); len(rows) != 2 { // both bounds inclusive
		t.Errorf("rows = %v", rows)
	}
	bad := View{Filters: []Filter{{"datum", "gte", "11-11-1989"}}}
	if _, _, err := bad.where(); err == nil {
		t.Error("invalid date accepted")
	}
	empty := View{Filters: []Filter{{"datum", "gte", ""}, {"ondertekenaar", "woorden", " . "}}}
	if where, _, err := empty.where(); err != nil || where != "" {
		t.Errorf("empty filters: %q %v", where, err)
	}
}

func TestKamerMultiSelect(t *testing.T) {
	db := dossierDB(t)
	both := View{Filters: []Filter{{"kamer", "in", "Tweede Kamer, Eerste Kamer"}}}
	if rows := collect(t, db, both); len(rows) != 13 {
		t.Errorf("both Kamers: %d rows", len(rows)) // 9 kamerstukken, 2 handelingen, 2 kamervragen
	}
	ek := View{Filters: []Filter{{"kamer", "in", "Eerste Kamer"}}}
	if rows := collect(t, db, ek); len(rows) != 1 {
		t.Errorf("Eerste Kamer: %d rows", len(rows))
	}
	bad := View{Filters: []Filter{{"kamer", "in", "Tweede Kamer, Senaat"}}}
	if _, _, err := bad.where(); err == nil {
		t.Error("unknown Kamer accepted")
	}
}

func ids(rows [][]string, col int) string {
	var out []string
	for _, r := range rows {
		out = append(out, r[col])
	}
	return fmt.Sprint(out)
}

// Filters belong to a document type: those of another type are ignored.
func TestTypeSpecificFilters(t *testing.T) {
	db := dossierDB(t)
	view := func(doctype string, fs ...Filter) View {
		return View{Filters: append([]Filter{{"doctype", "eq", doctype}}, fs...)}
	}
	cases := []struct {
		name string
		v    View
		want string // identifiers (column 1, after Documenttype)
	}{
		{"spreker", view("Handelingen", Filter{"spreker", "woorden", "ter veld"}), "[h2]"},
		{"dossier basis", view("Handelingen", Filter{"dossier", "eq", "23400"}), "[h1 h2]"},
		{"dossier hoofdstuk", view("Handelingen", Filter{"dossier", "eq", "23400 XVI"}), "[h2]"},
		{"pagina overlap", view("Handelingen", Filter{"pagina", "gte", "115"}, Filter{"pagina", "lte", "120"}), "[h1]"},
		{"kamerstuk dossier", view("Kamerstuk", Filter{"dossier", "eq", "23400"}), "[a1 a2 a3]"},
		{"aanhangsel exact", view("Kamervragen (Aanhangsel)", Filter{"aanhangsel", "eq", "74"}), "[q1]"},
		{"ondertekenaar genegeerd bij Handelingen",
			view("Handelingen", Filter{"ondertekenaar", "woorden", "de graaf"}), "[h1 h2]"},
	}
	for _, c := range cases {
		var col int
		for i, cc := range c.v.columns() {
			if cc.Key == "identifier" {
				col = i
			}
		}
		if got := ids(collect(t, db, c.v), col); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
	if _, _, err := view("Handelingen", Filter{"pagina", "gte", "tien"}).where(); err == nil {
		t.Error("invalid page accepted")
	}
}

// Handelingen per dossier: through the dossiers they discussed, with the
// title of the kamerstukken of that dossier.
func TestHandelingenPerDossier(t *testing.T) {
	db := dossierDB(t)
	v := View{Rij: "dossier", Filters: []Filter{{"doctype", "eq", "Handelingen"}}}
	rows := collect(t, db, v)
	if got := ids(rows, 1); got != "[23141 23400]" {
		t.Fatalf("dossiers = %s", got)
	}
	if rows[1][2] != "Begroting XV 1994" || rows[0][2] != "" {
		t.Errorf("titles = %q, %q", rows[0][2], rows[1][2])
	}
	// A dossier filter limits the rows to that dossier, not to the
	// handelingen that (also) discussed it.
	v.Filters = append(v.Filters, Filter{"dossier", "eq", "23400"})
	if got := ids(collect(t, db, v), 2); got != "[23400]" {
		t.Errorf("filtered dossiers = %s", got)
	}
	// Per dossier needs Kamerstukken or Handelingen.
	if (View{Rij: "dossier", Filters: []Filter{{"doctype", "eq", "Naamlijst"}}}).perDossier() {
		t.Error("Naamlijst per dossier")
	}
}

func TestMatchingNames(t *testing.T) {
	db := dossierDB(t)
	v := View{Filters: []Filter{{"kamer", "in", "Tweede Kamer"}}}
	names, err := v.matchingNames(db, "ondertekenaar", "de graaf", 10)
	if err != nil {
		t.Fatal(err)
	}
	// Within the Kamer filter: b5 (Eerste Kamer) does not count.
	want := "[{L. de Graaf 3} {mede namens de Minister, L. de Graaf 1}]"
	if fmt.Sprint(names) != want {
		t.Errorf("names = %v", names)
	}
}

// The links must be exactly those of kamerstukken.py (copied from its output).
func TestLinksAsScript(t *testing.T) {
	ks := "https://zoek.officielebekendmakingen.nl/resultaten?q=%28c.product-area%3D%3D%22sgd%22%29and%28%28dt.creator%3D%3D%22Tweede%20Kamer%20der%20Staten-Generaal%22%29or%28dt.creator%3D%3D%22Tweede%20Kamer%20OCV%20%252f%20UCV%22%29%29and%28%28dt.type%3D%3D%22Kamerstuk%22%29and%28w.dossiernummer%3D%3D%2223400%22%29%29&zv=&pg=10&col=Kamerstuk&svel=Datumdocument&svol=Oplopend&hist=1"
	hd := "https://zoek.officielebekendmakingen.nl/resultaten?q=%28c.product-area%3D%3D%22sgd%22%29and%28%28dt.creator%3D%3D%22Tweede%20Kamer%20der%20Staten-Generaal%22%29or%28dt.creator%3D%3D%22Tweede%20Kamer%20OCV%20%252f%20UCV%22%29%29and%28%28dt.type%3D%3D%22Handelingen%22%29and%28w.behandeldDossier%3D%3D%2223400%22%29%29&zv=&col=Handelingen&hist=1"
	if got := kamerstukkenURL("23400"); got != ks {
		t.Errorf("kamerstukkenURL =\n%s", got)
	}
	if got := handelingenURL("23400"); got != hd {
		t.Errorf("handelingenURL =\n%s", got)
	}
}

func TestExportDossierHasHyperlinks(t *testing.T) {
	db := dossierDB(t)
	v := View{Rij: "dossier", Filters: []Filter{{"doctype", "eq", "Kamerstuk"}, {"ondertekenaar", "woorden", "de vries"}}}
	out := filepath.Join(t.TempDir(), "x.xlsx")
	if err := writeExport(db, v, out, 1, nil); err != nil {
		t.Fatal(err)
	}
	f, err := excelize.OpenFile(out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// Columns: Ondertekenaar, Documenttype, Dossiernummer, Titel dossier, kamerstukken (E), handelingen (F).
	for _, cell := range []string{"E2", "F2"} {
		ok, link, err := f.GetCellHyperLink(sheetName, cell)
		if err != nil || !ok || !strings.HasPrefix(link, "https://zoek.officielebekendmakingen.nl/") {
			t.Errorf("%s: ok=%v link=%q err=%v", cell, ok, link, err)
		}
	}
}

func TestOutBase(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", "sgdmeta-export"},
		{"lijst", "lijst"},
		{"lijst.XLSX", "lijst"},
		{".xlsx", "sgdmeta-export"},
		{"../../etc/lijst", "lijst"},
	}
	for _, c := range cases {
		if got := outBase(c.in); got != c.want {
			t.Errorf("outBase(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// ---------------------------------------------------------------- export

func TestExportXLSX(t *testing.T) {
	db := mustOpen(t, fixtureDB(t, 1))
	out := filepath.Join(t.TempDir(), "x.xlsx")
	if err := writeExport(db, View{}, out, 3, nil); err != nil {
		t.Fatal(err)
	}
	f, err := excelize.OpenFile(out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rows, err := f.GetRows(sheetName)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 || rows[0][0] != "Identifier" || rows[1][0] != "k-1" {
		t.Errorf("rows = %v", rows)
	}
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(out), ".sgdmeta-export-*"))
	if len(leftovers) != 0 {
		t.Errorf("temporary files left: %v", leftovers)
	}
}

func TestExportTooManyRowsForExcel(t *testing.T) {
	db := mustOpen(t, fixtureDB(t, 1))
	out := filepath.Join(t.TempDir(), "x.xlsx")
	err := writeExport(db, View{}, out, excelMaxRows, nil)
	if err == nil || !strings.Contains(err.Error(), "kleiner") {
		t.Errorf("err = %v", err)
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("file written anyway")
	}
}

// ---------------------------------------------------------------- download

// fakeZenodo serves a record and its file, with Range support, and records
// the Range headers it received.
func fakeZenodo(t *testing.T, content []byte, checksum string) *[]string {
	t.Helper()
	var mu sync.Mutex
	ranges := []string{}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/api/records/1", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"files":[{"key":"plan.json","size":1,"checksum":"md5:00","links":{"self":"x"}},
			{"key":%q,"size":%d,"checksum":"md5:%s","links":{"self":"%s/file"}}]}`,
			dbFileName, len(content), checksum, srv.URL)
	})
	mux.HandleFunc("/file", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ranges = append(ranges, r.Header.Get("Range"))
		mu.Unlock()
		http.ServeContent(w, r, "f", time.Time{}, strings.NewReader(string(content)))
	})
	old := zenodoRecordURL
	zenodoRecordURL = srv.URL + "/api/records/1"
	t.Cleanup(func() { zenodoRecordURL = old })
	return &ranges
}

func md5hex(b []byte) string { s := md5.Sum(b); return hex.EncodeToString(s[:]) }

func TestDownloadResumes(t *testing.T) {
	content := []byte(strings.Repeat("sgdmeta ", 100_000))
	ranges := fakeZenodo(t, content, md5hex(content))
	dest := filepath.Join(t.TempDir(), "sub", dbFileName)
	os.MkdirAll(filepath.Dir(dest), 0o755)
	os.WriteFile(dest+".part", content[:300_000], 0o644) // an interrupted earlier run

	var last int64
	err := downloadDB(context.Background(), dest, func(_ string, done, _ int64) { last = done })
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(dest)
	if string(got) != string(content) {
		t.Error("content differs")
	}
	if fmt.Sprint(*ranges) != "[bytes=300000-]" {
		t.Errorf("ranges = %v", *ranges)
	}
	if last != int64(len(content)) {
		t.Errorf("last progress = %d", last)
	}
	if _, err := os.Stat(dest + ".part"); err == nil {
		t.Error(".part left behind")
	}
}

func TestDownloadRejectsWrongChecksum(t *testing.T) {
	content := []byte("inhoud")
	fakeZenodo(t, content, md5hex([]byte("iets anders")))
	dest := filepath.Join(t.TempDir(), dbFileName)
	err := downloadDB(context.Background(), dest, func(string, int64, int64) {})
	if err == nil || !strings.Contains(err.Error(), "beschadigd") {
		t.Fatalf("err = %v", err)
	}
	for _, p := range []string{dest, dest + ".part"} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s exists", p)
		}
	}
}
