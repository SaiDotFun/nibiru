package query

import (
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query/syntax"
)

const (
	DateLayout = syntax.DateFormat
	TimeLayout = syntax.TimeFormat
)

// Operator compares an indexed event attribute to a query operand.
type Operator uint8

const (
	OpLessEqual Operator = iota
	OpGreaterEqual
	OpLess
	OpGreater
	OpEqual
	OpContains
	OpExists
)

// Condition contains one predicate on a composite event attribute key.
type Condition struct {
	CompositeKey string
	Op           Operator
	Operand      any
}

// MustParse parses the query and panics on invalid input.
func MustParse(s string) *Query { return MustCompile(s) }

// Conditions returns parsed predicates with decimal operands as float64.
func (q *Query) Conditions() ([]Condition, error) { return q.conditions(false) }

// ConditionsWithExactDecimals returns parsed predicates with decimal operands
// as *big.Rat so the historical indexes can compare arbitrarily precise values.
func (q *Query) ConditionsWithExactDecimals() ([]Condition, error) {
	return q.conditions(true)
}

func (q *Query) conditions(exact bool) ([]Condition, error) {
	predicates, err := q.Syntax()
	if err != nil {
		return nil, err
	}
	conditions := make([]Condition, 0, len(predicates))
	for _, predicate := range predicates {
		c := Condition{CompositeKey: predicate.Tag}
		switch predicate.Op {
		case syntax.TLeq:
			c.Op = OpLessEqual
		case syntax.TGeq:
			c.Op = OpGreaterEqual
		case syntax.TLt:
			c.Op = OpLess
		case syntax.TGt:
			c.Op = OpGreater
		case syntax.TEq:
			c.Op = OpEqual
		case syntax.TContains:
			c.Op = OpContains
		case syntax.TExists:
			c.Op = OpExists
			conditions = append(conditions, c)
			continue
		default:
			return nil, fmt.Errorf("unsupported query operator: %v", predicate.Op)
		}

		arg := predicate.Arg
		switch arg.Type {
		case syntax.TString:
			c.Operand = arg.Value()
		case syntax.TDate, syntax.TTime:
			c.Operand = arg.Time()
		case syntax.TNumber:
			var err error
			c.Operand, err = numberOperand(arg.Value(), exact)
			if err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("unsupported query operand: %v", arg.Type)
		}
		conditions = append(conditions, c)
	}
	return conditions, nil
}

func numberOperand(value string, exact bool) (any, error) {
	if !strings.Contains(value, ".") {
		if n, ok := new(big.Int).SetString(value, 10); ok {
			return n, nil
		}
		return nil, fmt.Errorf("invalid integer operand %q", value)
	}
	if !exact {
		return strconv.ParseFloat(value, 64)
	}
	if n, ok := new(big.Rat).SetString(value); ok {
		return n, nil
	}
	return nil, fmt.Errorf("invalid decimal operand %q", value)
}
