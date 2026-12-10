package syntax

import "strings"

// Expr is a query expression. A pure conjunction stores its conditions as a flat
// list. Other expressions store their terms under an AND or OR operator.
type Expr struct {
	conditions Query
	terms      []Expr
	op         Token
}

// Conjunction returns the flat list of conditions of a pure conjunction.
func (e Expr) Conjunction() Query { return e.conditions }

// Operator returns TAnd or TOr for an expression with terms, or zero for a
// pure conjunction.
func (e Expr) Operator() Token { return e.op }

// Terms returns the terms of a boolean expression in query order.
func (e Expr) Terms() []Expr { return e.terms }

func (e Expr) String() string {
	if len(e.terms) == 0 {
		return e.conditions.String()
	}
	sep := " OR "
	if e.op == TAnd {
		sep = " AND "
	}
	parts := make([]string, len(e.terms))
	for i, term := range e.terms {
		part := term.String()
		if e.op == TAnd && term.op == TOr {
			part = "(" + part + ")"
		}
		parts[i] = part
	}
	return strings.Join(parts, sep)
}

func (e *Expr) addOr(term Expr) {
	if term.op == TOr {
		e.terms = append(e.terms, term.terms...)
	} else {
		e.terms = append(e.terms, term)
	}
}

func (e *Expr) addAnd(term Expr) {
	switch term.op {
	case TAnd:
		for _, child := range term.terms {
			e.addAnd(child)
		}
	case TOr:
		e.op = TAnd
		e.flushConditions()
		e.terms = append(e.terms, term)
	default:
		e.conditions = append(e.conditions, term.conditions...)
	}
}

// flushConditions groups adjacent conditions into one term of a mixed AND.
func (e *Expr) flushConditions() {
	if e.op == TAnd && len(e.conditions) != 0 {
		e.terms = append(e.terms, Expr{conditions: e.conditions})
		e.conditions = nil
	}
}
