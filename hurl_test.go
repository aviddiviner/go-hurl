package hurl_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	hurl "github.com/aviddiviner/go-hurl"
)

const token = "s3cr3t-t0k3n"

// newServer starts a test server and returns its URL.
func newServer(t *testing.T) string {
	var count atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /login", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "user", Value: r.FormValue("user"), Path: "/"})
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"token":%q}`, token)
	})
	mux.HandleFunc("GET /whoami", func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("user"); err == nil {
			fmt.Fprint(w, c.Value)
		}
	})
	// Like a server could, members gives back the credentials it was given.
	mux.HandleFunc("GET /members/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Authorization", r.Header.Get("Authorization"))
		fmt.Fprintf(w, `{"id":%s,"key":%q}`, r.PathValue("id"), r.URL.Query().Get("key"))
	})
	mux.HandleFunc("GET /forbidden", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"message":"Forbidden"}`)
	})
	mux.HandleFunc("GET /error", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	mux.HandleFunc("GET /slow", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("GET /old", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/new", http.StatusFound)
	})
	mux.HandleFunc("GET /new", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "new") })
	mux.HandleFunc("GET /count", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, count.Add(1)) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

func run(t *testing.T, src string, opts hurl.Options) *hurl.Result {
	t.Helper()
	res, err := hurl.Run(context.Background(), src, opts)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

const loginHurl = `POST {{host}}/login
[Form]
user: {{user}}
HTTP 200
[Captures]
token: jsonpath "$.token"
`

func TestCaptures(t *testing.T) {
	host := newServer(t)
	res := run(t, loginHurl, hurl.Options{Variables: map[string]string{"host": host, "user": "bob"}})
	if !res.Success || len(res.Entries) != 1 {
		t.Fatalf("result = %+v", res)
	}
	if !reflect.DeepEqual(res.Captures, map[string]string{"token": token}) {
		t.Errorf("captures = %v", res.Captures)
	}
	e := res.Entries[0]
	if e.Index != 1 || e.Line != 1 || e.Method != "POST" || e.URL != "{{host}}/login" || !e.Sent || len(e.Errors) != 0 {
		t.Errorf("entry = %+v", e)
	}
	if want := (hurl.Request{Method: "POST", URL: host + "/login"}); e.Request == nil || *e.Request != want {
		t.Errorf("request = %+v", e.Request)
	}
	if e.Response == nil || e.Response.StatusCode != 200 || e.Response.Header.Get("Content-Type") != "application/json" {
		t.Errorf("response = %+v", e.Response)
	}
	want := []hurl.Assert{{Line: 4, Source: "HTTP 200", Success: true}, {Line: 4, Source: "HTTP 200", Success: true}}
	if !reflect.DeepEqual(e.Asserts, want) {
		t.Errorf("asserts = %+v", e.Asserts)
	}
}

func TestSecretsAreRedacted(t *testing.T) {
	host := newServer(t)
	src := `GET {{host}}/members/7?key={{token}}
Authorization: Bearer {{token}}
HTTP 200
[Asserts]
header "X-Authorization" == "Bearer"
jsonpath "$.key" == "none"
jsonpath "$.id" == {{id}}
`
	res := run(t, src, hurl.Options{
		Variables: map[string]string{"host": host, "id": "7"},
		Secrets:   map[string]string{"token": token},
	})
	if res.Success || len(res.Entries) != 1 {
		t.Fatalf("result = %+v", res)
	}
	e := res.Entries[0]
	if e.URL != "{{host}}/members/7?key={{token}}" || e.Request.URL != host+"/members/7?key=***" {
		t.Errorf("url = %s, request = %+v", e.URL, e.Request)
	}
	if got := e.Response.Header.Get("X-Authorization"); got != "Bearer ***" {
		t.Errorf("header = %q", got)
	}
	// The variable id is an integer, as with --variable id=7.
	want := []hurl.Assert{
		{Line: 3, Source: "HTTP 200", Success: true},
		{Line: 3, Source: "HTTP 200", Success: true},
		{
			Line: 5, Source: `header "X-Authorization" == "Bearer"`,
			Actual: "string <Bearer ***>", Expected: "string <Bearer>",
			Message: "Assert failure: actual: string <Bearer ***> expected: string <Bearer>",
		},
		{
			Line: 6, Source: `jsonpath "$.key" == "none"`,
			Actual: "string <***>", Expected: "string <none>",
			Message: "Assert failure: actual: string <***> expected: string <none>",
		},
		{Line: 7, Source: `jsonpath "$.id" == {{id}}`, Success: true},
	}
	if !reflect.DeepEqual(e.Asserts, want) {
		t.Errorf("asserts = %+v", e.Asserts)
	}
	if len(e.Errors) != 0 {
		t.Errorf("errors = %+v", e.Errors)
	}

	// The body is the only place where the secret is.
	if got := string(e.Response.Body); got != `{"id":7,"key":"`+token+`"}` {
		t.Errorf("body = %s", got)
	}
	e.Response.Body = nil
	if dump, err := json.Marshal(res); err != nil || strings.Contains(string(dump), token) {
		t.Errorf("result = %s, %v", dump, err)
	}
}

func TestEmptySecret(t *testing.T) {
	host := newServer(t)
	res := run(t, loginHurl, hurl.Options{
		Variables: map[string]string{"host": host, "user": "bob"},
		Secrets:   map[string]string{"token": ""},
	})
	if e := res.Entries[0]; e.URL != "{{host}}/login" || e.Request.URL != host+"/login" {
		t.Errorf("entry = %+v, request = %+v", e, e.Request)
	}
}

// A capture that the file redacts is a secret from then on, but its value
// is still in Captures.
func TestRedactedCapture(t *testing.T) {
	host := newServer(t)
	src := strings.Replace(loginHurl, `"$.token"`, `"$.token" redact`, 1) + "\nGET {{host}}/members/7?key={{token}}\nHTTP 200\n"
	res := run(t, src, hurl.Options{Variables: map[string]string{"host": host, "user": "bob"}})
	if !res.Success || len(res.Entries) != 2 || res.Captures["token"] != token {
		t.Fatalf("result = %+v", res)
	}
	if got := res.Entries[1].Request.URL; got != host+"/members/7?key=***" {
		t.Errorf("url = %s", got)
	}
}

func TestBareForbidden(t *testing.T) {
	host := newServer(t)
	src := `GET {{host}}/forbidden
HTTP 200
[Asserts]
jsonpath "$.error.code" == "permission_denied"
`
	res := run(t, src, hurl.Options{Variables: map[string]string{"host": host}})
	if res.Success || len(res.Entries) != 1 {
		t.Fatalf("result = %+v", res)
	}
	e := res.Entries[0]
	var body struct{ Message string }
	if e.Response.StatusCode != 403 || json.Unmarshal(e.Response.Body, &body) != nil || body.Message != "Forbidden" {
		t.Errorf("response = %+v", e.Response)
	}
	// The explicit assert is not evaluated.
	want := []hurl.Assert{
		{Line: 2, Source: "HTTP 200", Success: true},
		{Line: 2, Source: "HTTP 200", Actual: "403", Expected: "200", Message: "Assert status code: actual value is <403>"},
	}
	if !reflect.DeepEqual(e.Asserts, want) || len(e.Errors) != 0 {
		t.Errorf("asserts = %+v, errors = %+v", e.Asserts, e.Errors)
	}
}

func TestEntryNotSent(t *testing.T) {
	host := newServer(t)
	src := `GET {{host}}/error
HTTP 200
[Captures]
id: jsonpath "$.id"

GET {{host}}/members/{{id}}
HTTP 200
`
	opts := hurl.Options{Variables: map[string]string{"host": host}}
	if res := run(t, src, opts); res.Success || len(res.Entries) != 1 {
		t.Errorf("result = %+v", res)
	}

	opts.ContinueOnError = true
	res := run(t, src, opts)
	if res.Success || len(res.Entries) != 2 || len(res.Captures) != 0 {
		t.Fatalf("result = %+v", res)
	}
	failed := hurl.Assert{Line: 2, Source: "HTTP 200", Actual: "500", Expected: "200", Message: "Assert status code: actual value is <500>"}
	if e := res.Entries[0]; !e.Sent || len(e.Asserts) != 2 || e.Asserts[1] != failed || len(e.Errors) != 0 {
		t.Errorf("entry = %+v", e)
	}
	want := hurl.Entry{
		Index: 2, Line: 6, Method: "GET", URL: "{{host}}/members/{{id}}",
		Errors: []hurl.Error{{Line: 6, Column: 24, Message: "Undefined variable: you must set the variable id"}},
	}
	if !reflect.DeepEqual(res.Entries[1], want) {
		t.Errorf("entry = %+v", res.Entries[1])
	}
}

func TestCancel(t *testing.T) {
	host := newServer(t)
	src := `GET {{host}}/slow
HTTP 200

GET {{host}}/new
HTTP 200
`
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	res, err := hurl.Run(ctx, src, hurl.Options{Variables: map[string]string{"host": host}, ContinueOnError: true})
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("cancelled after %v", elapsed)
	}
	if err != nil || res.Success || len(res.Entries) != 1 {
		t.Fatalf("result = %+v, %v", res, err)
	}
	want := hurl.Entry{
		Index: 1, Line: 1, Method: "GET", URL: "{{host}}/slow", Sent: true,
		Errors: []hurl.Error{{Line: 1, Column: 5, Message: "HTTP connection: (42) Operation was aborted: context canceled"}},
	}
	if !reflect.DeepEqual(res.Entries[0], want) {
		t.Errorf("entry = %+v", res.Entries[0])
	}
}

func TestTimeout(t *testing.T) {
	host := newServer(t)
	res := run(t, "GET {{host}}/slow\n", hurl.Options{Variables: map[string]string{"host": host}, Timeout: 100 * time.Millisecond})
	if res.Success || len(res.Entries) != 1 || len(res.Entries[0].Errors) != 1 {
		t.Fatalf("result = %+v", res)
	}
	if e := res.Entries[0]; !e.Sent || !strings.HasPrefix(e.Errors[0].Message, "HTTP connection: (28) Operation timed out after ") {
		t.Errorf("entry = %+v", e)
	}
}

func TestParseError(t *testing.T) {
	res, err := hurl.Run(context.Background(), "GET http://localhost\nHTTP abc\n", hurl.Options{FileName: "bad.hurl"})
	var perr *hurl.ParseError
	if res != nil || !errors.As(err, &perr) {
		t.Fatalf("result = %+v, err = %v", res, err)
	}
	want := hurl.ParseError{FileName: "bad.hurl", Line: 2, Column: 6, Message: "Parsing status code: HTTP status code is not valid"}
	if *perr != want || err.Error() != "bad.hurl:2:6: Parsing status code: HTTP status code is not valid" {
		t.Errorf("err = %#v, %q", perr, err.Error())
	}
}

func TestInvalidVariable(t *testing.T) {
	for _, variables := range []map[string]string{{"name": `"bob`}, {"newUuid": "1"}} {
		res, err := hurl.Run(context.Background(), "GET http://localhost\n", hurl.Options{Variables: variables})
		if res != nil || err == nil {
			t.Errorf("%v: result = %+v, err = %v", variables, res, err)
		}
	}
}

// The [Options] sections apply: redirects are followed and the entry holds
// the last call, and each attempt of a retried entry is in the result.
func TestFileOptions(t *testing.T) {
	host := newServer(t)
	src := "GET {{host}}/old\n[Options]\nlocation: true\nHTTP 200\n`new`\n\n" +
		"GET {{host}}/count\n[Options]\nretry: 5\nretry-interval: 1ms\nHTTP 200\n`3`\n"
	res := run(t, src, hurl.Options{Variables: map[string]string{"host": host}})
	if !res.Success || len(res.Entries) != 4 {
		t.Fatalf("result = %+v", res)
	}
	if e := res.Entries[0]; e.URL != "{{host}}/old" || e.Request.URL != host+"/new" || string(e.Response.Body) != "new" {
		t.Errorf("entry = %+v, request = %+v", e, e.Request)
	}
	for i, e := range res.Entries[1:] {
		body := e.Asserts[len(e.Asserts)-1]
		if e.Index != 2 || e.Line != 7 || body.Success != (i == 2) {
			t.Errorf("attempt %d = %+v", i+1, e)
		}
	}
	want := hurl.Assert{Line: 12, Source: "`3`", Actual: "1", Expected: "3", Message: "Assert body value: actual value is <1>"}
	if got := res.Entries[1].Asserts[2]; got != want {
		t.Errorf("assert = %+v", got)
	}
}

// Runs don't share cookies, whether they're concurrent or not.
func TestRunsAreIsolated(t *testing.T) {
	host := newServer(t)
	src := loginHurl + "\nGET {{host}}/whoami\nHTTP 200\n`{{user}}`\n"
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			user := fmt.Sprintf("user%d", i)
			res, err := hurl.Run(context.Background(), src, hurl.Options{Variables: map[string]string{"host": host, "user": user}})
			if err != nil || !res.Success {
				t.Errorf("%s: result = %+v, %v", user, res, err)
			}
		})
	}
	wg.Wait()

	res := run(t, "GET {{host}}/whoami\nHTTP 200\n``\n", hurl.Options{Variables: map[string]string{"host": host}})
	if !res.Success {
		t.Errorf("result = %+v", res)
	}
}

func TestNothingIsWritten(t *testing.T) {
	host := newServer(t)
	dir := t.TempDir()
	stdout, stderr := os.Stdout, os.Stderr
	defer func() { os.Stdout, os.Stderr = stdout, stderr }()
	var files []*os.File
	for _, name := range []string{"stdout", "stderr"} {
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		files = append(files, f)
	}
	os.Stdout, os.Stderr = files[0], files[1]

	// A failed assert, a runtime error, an output on standard output and a
	// parse error: what the hurl command prints.
	src := "GET {{host}}/error\nHTTP 200\n\nGET {{host}}/{{undefined}}\n\nGET {{host}}/new\n[Options]\noutput: -\n"
	res, err := hurl.Run(context.Background(), src, hurl.Options{Variables: map[string]string{"host": host}, ContinueOnError: true})
	if err != nil || res.Success || len(res.Entries) != 3 {
		t.Errorf("result = %+v, %v", res, err)
	}
	if _, err := hurl.Run(context.Background(), "GET\n", hurl.Options{}); err == nil {
		t.Error("no parse error")
	}

	for _, f := range files {
		if info, err := f.Stat(); err != nil || info.Size() != 0 {
			got, _ := os.ReadFile(f.Name())
			t.Errorf("%s: %q, %v", filepath.Base(f.Name()), got, err)
		}
	}
}
