// Package hurl runs Hurl files in-process, on the same runner as the hurl
// command of this module.
//
//	res, err := hurl.Run(ctx, src, hurl.Options{Variables: vars, Secrets: secrets})
//
// A run writes nothing to standard output or standard error, and keeps no
// state: what it did is in its Result.
package hurl

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aviddiviner/go-hurl/ast"
	"github.com/aviddiviner/go-hurl/internal/logger"
	"github.com/aviddiviner/go-hurl/internal/runner"
	"github.com/aviddiviner/go-hurl/internal/sourceerr"
	"github.com/aviddiviner/go-hurl/internal/term"
	"github.com/aviddiviner/go-hurl/internal/util"
	"github.com/aviddiviner/go-hurl/parser"
)

// Options are the options of a run. The zero value runs a file like
// `hurl --test` does.
type Options struct {
	// FileName names the source in a ParseError. The file isn't read.
	FileName string
	// Variables are the values of {{name}}. Their type is inferred as
	// --variable does: 1 is an integer, true a boolean, and "1" (with the
	// quotes) the string 1.
	Variables map[string]string
	// Secrets are string variables whose values are redacted to *** in the
	// Result, like --secret.
	Secrets map[string]string
	// ContinueOnError runs the entries after one that fails, like
	// --continue-on-error.
	ContinueOnError bool
	// Timeout is the maximum duration of each request (--max-time) and
	// ConnectTimeout of each connection (--connect-timeout). Zero is Hurl's
	// default of 300 seconds.
	Timeout        time.Duration
	ConnectTimeout time.Duration
}

// Result is the result of running a Hurl file.
type Result struct {
	// Success is false if an assert failed or an Error occurred.
	Success bool
	// Entries are the entries that ran, in order. An entry that is retried
	// or repeated is there once per attempt, with the same Index, and only
	// its last attempt counts for Success. Entries that are skipped, or that
	// come after the one that stopped the run, are not there.
	Entries []Entry
	// Captures are the values captured by the entries, as text. They are not
	// redacted, so that they can be given to the next run.
	Captures map[string]string
}

// Entry is one attempt at running an entry of the file.
type Entry struct {
	// Index is the 1-based index of the entry in the file, and Line the line
	// of its request.
	Index int
	Line  int
	// Method and URL are the request as written in the file, with its
	// templates.
	Method string
	URL    string
	// Sent is false if the request was never attempted, because it couldn't
	// be built: for instance, its URL uses a capture of an entry that failed.
	Sent bool
	// Request and Response are the last call made (the last redirect, with
	// the location option). They are nil if no response was received, which
	// for a request that was sent means a connection error or a timeout, in
	// Errors.
	Request  *Request
	Response *Response
	// Asserts are the asserts that were evaluated, the implicit ones
	// (HTTP 200, headers, body) first. When the HTTP version or status
	// doesn't match, the other asserts are not evaluated.
	Asserts []Assert
	// Errors are what went wrong other than a failed assert: a variable that
	// isn't defined, a connection error, a timeout, a capture with no
	// result...
	Errors []Error
}

// Request is an HTTP request as it was sent.
type Request struct {
	Method string
	// URL is the rendered URL, with its query string.
	URL string
}

// Response is an HTTP response.
type Response struct {
	StatusCode int
	Header     http.Header
	// Body is the body as received: it is not redacted, nor decompressed.
	Body []byte
}

// Assert is the outcome of an implicit or explicit assert.
type Assert struct {
	// Line is the line of the assert, and Source that line as written:
	// `HTTP 200`, `jsonpath "$.error.code" exists`.
	Line    int
	Source  string
	Success bool
	// Actual and Expected are the compared values of a failed assert, as
	// Hurl displays them: 500 and 200 for a status, `integer <1>` and
	// `string <1>` for a predicate. They are empty if the assert succeeded,
	// or failed before comparing anything.
	Actual   string
	Expected string
	// Message is the reason of the failure, on one line.
	Message string
}

// Error is a runtime error of an entry.
type Error struct {
	Line    int
	Column  int
	Message string
}

// ParseError is the error of Run for a source that isn't a valid Hurl file.
type ParseError struct {
	FileName string
	Line     int
	Column   int
	Message  string
}

func (e *ParseError) Error() string {
	if e.FileName == "" {
		return fmt.Sprintf("%d:%d: %s", e.Line, e.Column, e.Message)
	}
	return fmt.Sprintf("%s:%d:%d: %s", e.FileName, e.Line, e.Column, e.Message)
}

// Run parses src and runs its entries, like `hurl --test` on one file. The
// options that the file sets for its entries (location, retry, insecure...)
// apply, and the files it refers to, for a request body or with the output
// option, are resolved from the working directory.
//
// The error is for what prevents the run: a *ParseError, or a variable of
// opts that is invalid. Failed requests, captures and asserts are in the
// Result.
//
// Cancelling ctx aborts the request in flight. Its entry gets an Error and is
// the last of the Result, even with ContinueOnError.
//
// Each run has its own cookies and connections, so runs can be concurrent.
func Run(ctx context.Context, src string, opts Options) (*Result, error) {
	src = strings.TrimPrefix(src, "\ufeff")
	file, perr := parser.ParseHurlFile(src)
	if perr != nil {
		_, message, _ := strings.Cut(perr.Error(), ": ")
		return nil, &ParseError{FileName: opts.FileName, Line: perr.Pos.Line, Column: perr.Pos.Column, Message: message}
	}
	variables, err := opts.variables()
	if err != nil {
		return nil, err
	}

	options := runner.DefaultRunnerOptions()
	options.ContinueOnError = opts.ContinueOnError
	if opts.Timeout > 0 {
		options.Timeout = opts.Timeout
	}
	if opts.ConnectTimeout > 0 {
		options.ConnectTimeout = opts.ConnectTimeout
	}
	if dir, err := os.Getwd(); err == nil {
		options.ContextDir = util.NewContextDir(dir, dir)
	}

	// What the runner prints is buffered, and dropped.
	stdout := term.NewStdout(term.WriteModeBuffered)
	l := logger.New(logger.LoggerOptions{}, term.NewStderr(term.WriteModeBuffered), variables.Secrets())
	result := runner.RunEntries(ctx, file.Entries, src, nil, options, variables, stdout, nil, l)
	return newResult(file, src, &result), nil
}

func (o Options) variables() (*runner.VariableSet, error) {
	variables := runner.NewVariableSet()
	for name, s := range o.Variables {
		value, err := runner.ParseVariableValue(s)
		if err != nil {
			return nil, fmt.Errorf("hurl: variable %s: %s", name, err)
		}
		variables.Insert(name, value)
	}
	for name, s := range o.Secrets {
		variables.InsertSecret(name, s)
	}
	for name := range variables.All() {
		if ast.IsVariableReserved(name) {
			return nil, fmt.Errorf("hurl: variable %s conflicts with the %s function", name, name)
		}
	}
	return variables, nil
}

func newResult(file *ast.HurlFile, src string, r *runner.HurlResult) *Result {
	// Captures can be secrets too, so secrets are those at the end of the
	// run. An empty one would be found, and redacted, between every character.
	secrets := slices.DeleteFunc(r.Variables.Secrets(), func(s string) bool { return s == "" })
	redact := func(s string) string { return util.Redact(s, secrets) }
	lines := sourceerr.Lines(src)

	result := &Result{Success: r.Success, Captures: map[string]string{}}
	for i := range r.Entries {
		e := &r.Entries[i]
		result.Entries = append(result.Entries, newEntry(&file.Entries[e.EntryIndex.ToZeroBased()], e, lines, redact))
		for _, c := range e.Captures {
			result.Captures[c.Name] = c.Value.String()
		}
	}
	return result
}

func newEntry(entry *ast.Entry, r *runner.EntryResult, lines []string, redact func(string) string) Entry {
	e := Entry{
		Index:  r.EntryIndex.Get(),
		Line:   entry.SourceInfo().Start.Line,
		Method: entry.Request.Method.String(),
		URL:    redact(entry.Request.URL.ToSource()),
	}
	if n := len(r.Calls); n > 0 {
		call := &r.Calls[n-1]
		header := http.Header{}
		for _, h := range call.Response.Headers.All() {
			header.Add(h.Name, redact(h.Value))
		}
		e.Sent = true
		e.Request = &Request{Method: call.Request.Method, URL: redact(call.Request.Url.String())}
		e.Response = &Response{StatusCode: int(call.Response.Status), Header: header, Body: call.Response.Body}
	}

	failed := 0
	for _, a := range r.Asserts {
		assert := newAssert(a, lines, redact)
		if !assert.Success {
			failed++
		}
		e.Asserts = append(e.Asserts, assert)
	}
	// The runner lists the errors of the failed asserts first: these are
	// already in Asserts.
	for _, err := range r.Errors[min(failed, len(r.Errors)):] {
		// A request that the HTTP client failed to execute has no call.
		if _, ok := err.Kind.(runner.RunnerErrorHTTP); ok {
			e.Sent = true
		}
		pos := err.SourceInfo().Start
		e.Errors = append(e.Errors, Error{Line: pos.Line, Column: pos.Column, Message: redact(message(err))})
	}
	return e
}

func newAssert(a runner.AssertResult, lines []string, redact func(string) string) Assert {
	assert := Assert{Line: a.Line(), Success: true}
	if a.Line() >= 1 && a.Line() <= len(lines) {
		assert.Source = redact(strings.TrimSpace(lines[a.Line()-1]))
	}
	err := a.ToRunnerError()
	if err == nil {
		return assert
	}
	assert.Success = false
	assert.Message = redact(message(err))

	var actual, expected string
	switch a := a.(type) {
	case runner.AssertResultImplicitVersion:
		actual, expected = a.Actual, a.Expected
	case runner.AssertResultImplicitStatus:
		actual, expected = strconv.FormatUint(a.Actual, 10), strconv.FormatUint(a.Expected, 10)
	case runner.AssertResultImplicitHeader:
		if a.ActualErr == nil {
			actual, expected = a.Actual, a.Expected
		}
	case runner.AssertResultImplicitBody:
		if a.ActualErr == nil && a.ExpectedErr == nil {
			actual, expected = a.Actual.String(), a.Expected.String()
		}
	case runner.AssertResultExplicit:
		if k, ok := err.Kind.(runner.RunnerErrorAssertFailure); ok {
			actual, expected = k.Actual, k.Expected
		}
	}
	assert.Actual, assert.Expected = redact(actual), redact(expected)
	return assert
}

// message returns the description and the detail of a runner error, on one
// line.
func message(err *runner.RunnerError) string {
	detail := strings.Join(strings.Fields(err.Detail()), " ")
	if detail == "" {
		return err.Description()
	}
	return err.Description() + ": " + detail
}
