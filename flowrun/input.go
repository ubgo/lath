package flowrun

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"
)

// ErrUsage marks a mistake in the command line.
var ErrUsage = errors.New("usage")

func usagef(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrUsage, fmt.Sprintf(format, args...))
}

// inputFlag gives the whole input as JSON: --input='{"env":"prod"}'.
const inputFlag = "input"

var durationType = reflect.TypeOf(time.Duration(0))

// parseInput builds a flow's input from the words after the flow's name:
//
//   - --input=<json> sets the whole input first;
//   - plain words fill the input's simple fields (text, numbers, true or
//     false, durations) in the order the struct declares them, or are the
//     input itself when it is a string;
//   - --<field>=<value> sets one field by its JSON name (or its Go name, in
//     any case); a value starting with { or [ is read as JSON; a bare
//     --<field> sets a true/false field to true.
//
// Anything else is refused with ErrUsage, naming the fields there are.
func parseInput[In any](args []string) (In, error) {
	var in In
	rv := reflect.ValueOf(&in).Elem()
	var words []string
	type set struct{ name, value string }
	var flags []set
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			words = append(words, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "--") || len(a) == 2 {
			words = append(words, a)
			continue
		}
		name, value, hasValue := strings.Cut(a[2:], "=")
		if !hasValue {
			value = "\x00bare"
		}
		if name == inputFlag {
			if !hasValue {
				return in, usagef("--%s needs =<json>", inputFlag)
			}
			if err := json.Unmarshal([]byte(value), &in); err != nil {
				return in, usagef("--%s: %v", inputFlag, err)
			}
			continue
		}
		flags = append(flags, set{name, value})
	}

	if rv.Kind() == reflect.String {
		if len(flags) > 0 {
			return in, usagef("the input is one word; --%s is not one of its fields", flags[0].name)
		}
		switch len(words) {
		case 0:
		case 1:
			rv.SetString(words[0])
		default:
			return in, usagef("the input is one word, got %d: %s", len(words), strings.Join(words, " "))
		}
		return in, nil
	}
	if rv.Kind() != reflect.Struct {
		if len(words)+len(flags) > 0 {
			return in, usagef("this flow's input is a %s: give it with --%s=<json>", rv.Type(), inputFlag)
		}
		return in, nil
	}

	fields := fieldsOf(rv.Type())
	var simple []field
	for _, f := range fields {
		if f.simple {
			simple = append(simple, f)
		}
	}
	if len(words) > len(simple) {
		return in, usagef("too many words (%d); this flow takes %s", len(words), describeFields(simple))
	}
	for i, w := range words {
		if err := setScalar(rv.FieldByIndex(simple[i].index), w); err != nil {
			return in, usagef("%s: %v", simple[i].name, err)
		}
	}
	for _, s := range flags {
		f, ok := lookup(fields, s.name)
		if !ok {
			return in, usagef("this flow has no field %q; it takes %s", s.name, describeFields(fields))
		}
		fv := rv.FieldByIndex(f.index)
		switch {
		case s.value == "\x00bare" && fv.Kind() == reflect.Bool:
			fv.SetBool(true)
		case s.value == "\x00bare":
			return in, usagef("--%s needs =<value>", s.name)
		case f.simple:
			// Text as it is typed, even when it starts with [ or { (an
			// IPv6 site such as [::1]:443).
			if err := setScalar(fv, s.value); err != nil {
				return in, usagef("--%s: %v", s.name, err)
			}
		case strings.HasPrefix(s.value, "{") || strings.HasPrefix(s.value, "["):
			if err := json.Unmarshal([]byte(s.value), fv.Addr().Interface()); err != nil {
				return in, usagef("--%s: %v", s.name, err)
			}
		default:
			return in, usagef("--%s is a %s: give it as JSON", s.name, fv.Type())
		}
	}
	return in, nil
}

type field struct {
	name   string // the JSON name
	goName string
	index  []int
	simple bool
}

func fieldsOf(t reflect.Type) []field {
	var out []field
	for _, sf := range reflect.VisibleFields(t) {
		if !sf.IsExported() || sf.Anonymous {
			continue
		}
		name := sf.Name
		if tag, ok := sf.Tag.Lookup("json"); ok {
			n, _, _ := strings.Cut(tag, ",")
			if n == "-" {
				continue
			}
			if n != "" {
				name = n
			}
		}
		out = append(out, field{name: name, goName: sf.Name, index: sf.Index, simple: isScalar(sf.Type)})
	}
	return out
}

func lookup(fields []field, name string) (field, bool) {
	for _, f := range fields {
		if f.name == name {
			return f, true
		}
	}
	for _, f := range fields {
		if strings.EqualFold(f.goName, name) || strings.EqualFold(f.name, name) {
			return f, true
		}
	}
	return field{}, false
}

func describeFields(fs []field) string {
	if len(fs) == 0 {
		return "no fields"
	}
	names := make([]string, len(fs))
	for i, f := range fs {
		names[i] = f.name
	}
	return strings.Join(names, ", ")
}

func isScalar(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.String, reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return true
	}
	return false
}

func setScalar(v reflect.Value, s string) error {
	if v.Type() == durationType {
		d, err := time.ParseDuration(s)
		if err != nil {
			return err
		}
		v.SetInt(int64(d))
		return nil
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(s)
	case reflect.Bool:
		b, err := strconv.ParseBool(s)
		if err != nil {
			return err
		}
		v.SetBool(b)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, err := strconv.ParseInt(s, 10, v.Type().Bits())
		if err != nil {
			return err
		}
		v.SetInt(n)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n, err := strconv.ParseUint(s, 10, v.Type().Bits())
		if err != nil {
			return err
		}
		v.SetUint(n)
	case reflect.Float32, reflect.Float64:
		n, err := strconv.ParseFloat(s, v.Type().Bits())
		if err != nil {
			return err
		}
		v.SetFloat(n)
	default:
		return fmt.Errorf("cannot set a %s from text", v.Type())
	}
	return nil
}
