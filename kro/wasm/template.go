// Template handling ported from kro's pkg/graph/parser (cel.go, parser.go),
// which keeps these helpers unexported.
//
// Copyright 2025 The Kubernetes Authors.
// Licensed under the Apache License, Version 2.0.

//go:build js && wasm

package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	exprStart = "${"
	exprEnd   = "}"
)

// ErrNestedExpression is returned for a nested expression that is not escaped
// with quotes: ${outer("${inner}")} is allowed, but ${outer(${inner})} is not.
var ErrNestedExpression = errors.New("nested expressions are not allowed unless inside string literals")

// ErrUnterminatedExpression is returned when a "${" has no matching closing
// "}" before the end of the input. Such input was previously swallowed and
// treated as literal string data, silently discarding the author's intent.
var ErrUnterminatedExpression = errors.New("unterminated expression")

// exprMatch holds a parsed CEL expression and its position in the original string.
type exprMatch struct {
	expr  string // Expression content (without ${})
	start int    // Position where ${ starts
	end   int    // Position after closing }
}

// extractExpressions extracts all non-nested CEL expressions from a string,
// returning each expression along with its start/end position.
func extractExpressions(str string) ([]exprMatch, error) {
	var matches []exprMatch

	start := 0
	// Iterate over the string and find all expressions
	for start < len(str) {
		// Find the start of the next expression. If none is found, break
		startIdx := strings.Index(str[start:], exprStart)
		if startIdx == -1 {
			break
		}
		// Adjust the start index to the actual position in the string
		startIdx += start

		// We need to find the matching end bracket, being careful about
		// nested expressions, dictionary building expressions, and string literals
		bracketCount := 1
		endIdx := startIdx + len(exprStart)
		inStringLiteral := false
		var quoteChar byte // the opening quote of the current literal ('\'' or '"')
		escapeNext := false

		for endIdx < len(str) {
			c := str[endIdx]

			// Handle escape sequences inside string literals
			if escapeNext {
				escapeNext = false
				endIdx++
				continue
			}

			// Check for escape character inside string literals
			if inStringLiteral && c == '\\' {
				escapeNext = true
				endIdx++
				continue
			}

			// Handle string literal boundaries. CEL allows both single- and
			// double-quoted string literals; a quote of the other kind inside
			// a literal is ordinary text, so we only close on the same quote
			// character that opened the literal.
			if inStringLiteral {
				if c == quoteChar {
					inStringLiteral = false
					quoteChar = 0
				}
			} else if c == '"' || c == '\'' {
				inStringLiteral = true
				quoteChar = c
			} else {
				// Only count braces when not inside a string literal
				if c == '{' {
					bracketCount++
				} else if c == '}' {
					bracketCount--
					if bracketCount == 0 {
						break
					}
				} else if endIdx+1 < len(str) && str[endIdx:endIdx+2] == "${" {
					// Allow nested expressions, but only if they are escaped
					// with quotes (single or double).
					if prev := str[endIdx-1]; prev != '"' && prev != '\'' {
						return nil, ErrNestedExpression
					}
				}
			}
			endIdx++
		}

		if bracketCount != 0 {
			// A "${" that never closes before EOF is an authoring error, not
			// literal data: report it rather than silently swallowing it.
			return nil, fmt.Errorf("%w starting at offset %d", ErrUnterminatedExpression, startIdx)
		}

		// The expression is the substring between the start and end indices
		// of '${' and the matching '}'
		expr := str[startIdx+len(exprStart) : endIdx]
		matches = append(matches, exprMatch{
			expr:  expr,
			start: startIdx,
			end:   endIdx + 1,
		})
		start = endIdx + 1
	}
	return matches, nil
}

// IsStandaloneExpression returns true if the string is a single, complete non-nested expression.
// It returns an error if it encounters a nested expression.
func IsStandaloneExpression(str string) (bool, error) {
	matches, err := extractExpressions(str)
	if err != nil {
		return false, err
	}

	return len(matches) == 1 && matches[0].start == 0 && matches[0].end == len(str), nil
}

func buildStringTemplate(original string, matches []exprMatch) string {
	var parts []string
	pos := 0
	for _, m := range matches {
		if m.start > pos {
			parts = append(parts, strconv.Quote(original[pos:m.start]))
		}
		parts = append(parts, "("+m.expr+")")
		pos = m.end
	}
	if pos < len(original) {
		parts = append(parts, strconv.Quote(original[pos:]))
	}
	return strings.Join(parts, " + ")
}
