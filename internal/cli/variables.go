package cli

import (
	"strings"

	"github.com/aviddiviner/go-hurl/ast"
	"github.com/aviddiviner/go-hurl/internal/runner"
)

// typeKind is how variables are typed.
type typeKind int

const (
	// typeInferred infers the variable type from its value.
	typeInferred typeKind = iota
	// typeString forces variables to be strings.
	typeString
)

// parseVariable parses "name=value" as a name and a value.
func parseVariable(s string, kind typeKind) (string, runner.Value, error) {
	name, value, ok := strings.Cut(s, "=")
	if !ok {
		return "", nil, optionsErrorf("Missing value for variable %s!", s)
	}
	if ast.IsVariableReserved(name) {
		return "", nil, optionsErrorf("Variable %s conflicts with the %s function, use a different name.", name, name)
	}
	v, err := parseVariableValue(value, kind)
	if err != nil {
		return "", nil, err
	}
	return name, v, nil
}

// parseVariableValue parses a variable value. With typeInferred, the type
// is inferred from s (true is a boolean, 1 an integer...).
func parseVariableValue(s string, kind typeKind) (runner.Value, error) {
	if kind == typeString {
		return runner.NewString(s), nil
	}
	v, err := runner.ParseVariableValue(s)
	if err != nil {
		return nil, optionsErrorf("%s", err)
	}
	return v, nil
}

// addSecret adds a secret, which can't be reassigned.
func addSecret(secrets map[string]string, name string, value runner.Value) error {
	if _, ok := secrets[name]; ok {
		return optionsErrorf("secret '%s' can't be reassigned", name)
	}
	s, ok := value.(runner.ValueString)
	if !ok {
		panic("Secrets must be string")
	}
	secrets[name] = s.Value
	return nil
}
