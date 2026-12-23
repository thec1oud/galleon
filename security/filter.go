package security

import (
	"context"
	"fmt"
	"reflect"
)

// Filterer is a Decider that can also answer "which resources may this
// subject do this action on?" as a predicate over their attributes, so a
// list operation can filter in its query rather than fetch rows only to
// drop them. It is an optional capability, found with a type assertion.
//
// A filter must be sound: every resource it matches must be one Check
// allows. The securitytest conformance suite checks that.
type Filterer interface {
	Filter(ctx context.Context, q FilterQuery) (Filter, error)
}

// FilterQuery asks which resources of a type the subject may act on.
type FilterQuery struct {
	Subject      Principal
	Action       string
	ResourceType string
	Context      OperatingContext
}

// FilterOp is what a Filter node tests.
type FilterOp uint8

const (
	FilterNever  FilterOp = iota // matches nothing; the zero Filter
	FilterAlways                 // matches everything
	FilterAnd                    // all of Args match
	FilterOr                     // any of Args match
	FilterNot                    // Args[0] is false, not merely unknown
	FilterEq                     // the attribute Field equals Value
	FilterIn                     // the attribute Field equals one of Values
)

// Filter is a predicate over a resource's attributes. The zero Filter
// matches nothing, so a filter left unset denies.
type Filter struct {
	Op     FilterOp
	Field  string   // for FilterEq and FilterIn
	Value  any      // for FilterEq
	Values []any    // for FilterIn
	Args   []Filter // for FilterAnd, FilterOr and FilterNot
}

// Filter constructors.
func Always() Filter                    { return Filter{Op: FilterAlways} }
func Never() Filter                     { return Filter{Op: FilterNever} }
func And(fs ...Filter) Filter           { return Filter{Op: FilterAnd, Args: fs} }
func Or(fs ...Filter) Filter            { return Filter{Op: FilterOr, Args: fs} }
func Not(f Filter) Filter               { return Filter{Op: FilterNot, Args: []Filter{f}} }
func Eq(field string, value any) Filter { return Filter{Op: FilterEq, Field: field, Value: value} }
func In(field string, values ...any) Filter {
	return Filter{Op: FilterIn, Field: field, Values: values}
}

// Match reports whether a resource with attrs matches f. As in SQL, a
// comparison that can't be made is neither true nor false but unknown, and
// so is its negation, so neither Eq nor Not(Eq) matches a resource without
// the attribute, one whose value is nil, or one whose value is of another Go
// type, as an int and an int64 are. A malformed filter, such as a FilterNot
// without exactly one argument, is unknown too. Match reports true only for
// a filter that is true.
func (f Filter) Match(attrs Attributes) bool { return f.eval(attrs) == yes }

// truth is a filter's value: SQL's three-valued logic.
type truth int8

const (
	no      truth = -1
	unknown truth = 0
	yes     truth = 1
)

func (f Filter) eval(attrs Attributes) truth {
	switch f.Op {
	case FilterNever:
		return no
	case FilterAlways:
		return yes
	case FilterAnd, FilterOr:
		if len(f.Args) == 0 {
			return unknown
		}
		t := f.Args[0].eval(attrs)
		for _, a := range f.Args[1:] {
			if f.Op == FilterAnd {
				t = min(t, a.eval(attrs))
			} else {
				t = max(t, a.eval(attrs))
			}
		}
		return t
	case FilterNot:
		if len(f.Args) == 1 {
			return -f.Args[0].eval(attrs)
		}
	case FilterEq:
		if v, ok := attrs.Get(f.Field); ok {
			return equal(v, f.Value)
		}
	case FilterIn:
		v, ok := attrs.Get(f.Field)
		if !ok || v == nil {
			return unknown
		}
		t := no
		for _, x := range f.Values {
			t = max(t, equal(v, x))
		}
		return t
	}
	return unknown
}

func (f Filter) String() string {
	switch f.Op {
	case FilterNever:
		return "never"
	case FilterAlways:
		return "always"
	case FilterAnd, FilterOr:
		op := " and "
		if f.Op == FilterOr {
			op = " or "
		}
		s := "("
		for i, a := range f.Args {
			if i > 0 {
				s += op
			}
			s += a.String()
		}
		return s + ")"
	case FilterNot:
		if len(f.Args) == 1 {
			return "not " + f.Args[0].String()
		}
	case FilterEq:
		return fmt.Sprintf("%s = %v", f.Field, f.Value)
	case FilterIn:
		return fmt.Sprintf("%s in %v", f.Field, f.Values)
	}
	return fmt.Sprintf("filter(%d)", f.Op)
}

// equal compares two attribute values of the same type. It is unknown
// whether nil, values of different types, or values that aren't comparable
// are equal.
func equal(a, b any) (t truth) {
	defer func() {
		if recover() != nil { // a comparable type holding an incomparable value
			t = unknown
		}
	}()
	if a == nil || b == nil {
		return unknown
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb || !ta.Comparable() {
		return unknown
	}
	if a == b {
		return yes
	}
	return no
}
