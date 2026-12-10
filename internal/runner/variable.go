package runner

import (
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// Visibility of a variable value.
type Visibility int

const (
	// VisibilityPublic values are always visible.
	VisibilityPublic Visibility = iota
	// VisibilitySecret values are redacted from standard error and reports.
	VisibilitySecret
)

// Variable is a named Value.
type Variable struct {
	Name       string
	Value      Value
	Visibility Visibility
}

// IsSecret reports whether this variable is secret.
func (v Variable) IsSecret() bool { return v.Visibility == VisibilitySecret }

// ParseVariableValue infers the value of a variable from its text, as
// --variable does: true is a boolean, 1 an integer, 1.5 a float, null is
// null, and anything else a string, which can be double-quoted ("1" is the
// string 1).
func ParseVariableValue(s string) (Value, error) {
	switch s {
	case "true":
		return NewBool(true), nil
	case "false":
		return NewBool(false), nil
	case "null":
		return ValueNull{}, nil
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return NewInteger(n), nil
	}
	if allNumeric(s) {
		return ValueNumber{Value: NumberBigInteger{Value: s}}, nil
	}
	if f, ok := ParseFloat(s); ok {
		return NewFloat(f), nil
	}
	if rest, ok := strings.CutPrefix(s, `"`); ok {
		if rest, ok := strings.CutSuffix(rest, `"`); ok {
			return NewString(rest), nil
		}
		return nil, errors.New("Value should end with a double quote")
	}
	return NewString(s), nil
}

// allNumeric is Rust's s.chars().all(char::is_numeric) (true for "").
func allNumeric(s string) bool {
	for _, c := range s {
		if !unicode.IsNumber(c) {
			return false
		}
	}
	return true
}

// VariableSet is a set of variables, either injected at the start of the
// execution, or inserted during a run. The zero value is an empty set.
type VariableSet struct {
	variables map[string]Variable
	// secrets holds every secret value ever inserted: what's a secret
	// remains a secret forever, even if the variable gets a new value.
	secrets map[string]struct{}
}

// NewVariableSet returns an empty set of variables.
func NewVariableSet() *VariableSet {
	return &VariableSet{variables: map[string]Variable{}, secrets: map[string]struct{}{}}
}

// VariableSetFrom returns a set of public variables.
func VariableSetFrom(variables map[string]Value) *VariableSet {
	vs := NewVariableSet()
	for name, value := range variables {
		vs.Insert(name, value)
	}
	return vs
}

// Clone returns a copy of this set.
func (vs *VariableSet) Clone() *VariableSet {
	return &VariableSet{variables: maps.Clone(vs.variables), secrets: maps.Clone(vs.secrets)}
}

// Insert inserts a public variable.
func (vs *VariableSet) Insert(name string, value Value) {
	vs.init()
	vs.variables[name] = Variable{Name: name, Value: value, Visibility: VisibilityPublic}
}

// InsertSecret inserts a secret string variable, and registers its value
// as a secret.
func (vs *VariableSet) InsertSecret(name, value string) {
	vs.init()
	vs.secrets[value] = struct{}{}
	vs.variables[name] = Variable{Name: name, Value: ValueString{value}, Visibility: VisibilitySecret}
}

func (vs *VariableSet) init() {
	if vs.variables == nil {
		vs.variables = map[string]Variable{}
		vs.secrets = map[string]struct{}{}
	}
}

// Get returns the variable named name.
func (vs *VariableSet) Get(name string) (Variable, bool) {
	v, ok := vs.variables[name]
	return v, ok
}

// All returns all the variables, in no particular order (like Rust's
// HashMap iteration).
func (vs *VariableSet) All() map[string]Variable { return vs.variables }

// Secrets returns all the secret values, sorted.
func (vs *VariableSet) Secrets() []string {
	return slices.Sorted(maps.Keys(vs.secrets))
}
