package lazycloud

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// callArguments is an invocation's input: positional and keyword arguments,
// as every SDK sends them.
type callArguments struct {
	Args   []jsontext.Value          `json:"args"`
	Kwargs map[string]jsontext.Value `json:"kwargs"`
}

// invalidInputError is a call whose arguments do not fit the handler.
type invalidInputError struct{ message string }

func (e invalidInputError) Error() string { return e.message }

func invalidInput(format string, args ...any) error {
	return invalidInputError{fmt.Sprintf(format, args...)}
}

// handlerCall runs a typed handler on arguments that arrived as JSON.
type handlerCall func(context.Context, callArguments) (any, error)

func callOf[In, Out any](handler func(context.Context, In) (Out, error)) handlerCall {
	d := newDecoder()
	return func(ctx context.Context, arguments callArguments) (any, error) {
		var in In
		if err := d.bind(arguments, reflect.ValueOf(&in).Elem()); err != nil {
			return nil, err
		}
		return handler(ctx, in)
	}
}

func readArguments(payload []byte) (callArguments, error) {
	var arguments callArguments
	if err := json.Unmarshal(payload, &arguments, json.RejectUnknownMembers(true)); err != nil {
		return arguments, invalidInput("invalid arguments: %v", err)
	}
	return arguments, nil
}

// decoder reads JSON into Go values by the rules of their client contract. It
// refuses an absent required member and a null no type allows, which
// encoding/json reads as zero values, and takes numbers and booleans written
// as text, which is how a query string carries them.
type decoder struct {
	fields  sync.Map // reflect.Type to []field
	options json.Options
}

func newDecoder() *decoder {
	d := &decoder{}
	d.options = json.WithUnmarshalers(json.UnmarshalFromFunc(d.value))
	return d
}

func (d *decoder) fieldsOf(t reflect.Type) ([]field, error) {
	if known, ok := d.fields.Load(t); ok {
		return known.([]field), nil
	}
	fields, err := structFields(t)
	if err == nil {
		d.fields.Store(t, fields)
	}
	return fields, err
}

func (d *decoder) bind(arguments callArguments, in reflect.Value) error {
	fields, err := d.fieldsOf(in.Type())
	if err != nil {
		return err
	}
	if len(arguments.Args) > len(fields) {
		return invalidInput("too many positional arguments")
	}
	given := maps.Clone(arguments.Kwargs)
	if given == nil {
		given = map[string]jsontext.Value{}
	}
	for i, value := range arguments.Args {
		if _, twice := given[fields[i].name]; twice {
			return invalidInput("multiple values for argument '%s'", fields[i].name)
		}
		given[fields[i].name] = value
	}
	for _, f := range fields {
		value, ok := given[f.name]
		delete(given, f.name)
		target := in.FieldByIndex(f.index)
		if !ok {
			if f.required {
				return invalidInput("missing a required argument: '%s'", f.name)
			}
			if err := d.fill(f, target); err != nil {
				return argumentError(f.name, err)
			}
			continue
		}
		err := json.Unmarshal(value, target.Addr().Interface(), d.options)
		if err == nil {
			err = f.hints.check(target)
		}
		if err != nil {
			return argumentError(f.name, err)
		}
	}
	if len(given) > 0 {
		return invalidInput("got an unexpected keyword argument '%s'", slices.Min(slices.Collect(maps.Keys(given))))
	}
	return nil
}

// fill gives an absent member its default.
func (d *decoder) fill(f field, target reflect.Value) error {
	if f.fallback == nil {
		return nil
	}
	if err := json.Unmarshal(f.fallback, target.Addr().Interface(), d.options); err != nil {
		return fmt.Errorf("its default: %w", err)
	}
	return nil
}

func (d *decoder) checkDefault(f field) error {
	target := reflect.New(f.goType).Elem()
	if err := d.fill(f, target); err != nil {
		return err
	}
	return f.hints.check(target)
}

func (d *decoder) value(dec *jsontext.Decoder, v any) error {
	target := reflect.ValueOf(v).Elem()
	t, kind := target.Type(), target.Kind()
	if dec.PeekKind() == jsontext.KindNull && kind != reflect.Pointer && kind != reflect.Interface &&
		(!marshalsJSON(t) || timeFormat(t) != "") {
		return invalidInput("Input should be a valid %s, not null", typeName(t))
	}
	switch {
	case ownsJSON(t):
	case kind == reflect.Bool, isInteger(kind), isFloat(kind):
		raw, err := dec.ReadValue()
		if err != nil {
			return fmt.Errorf("read a %s: %w", kind, err)
		}
		if json.Unmarshal(scalar(kind, raw), v) != nil {
			return invalidInput("Input should be a valid %s", typeName(t))
		}
		return nil
	case kind == reflect.Struct && dec.PeekKind() == jsontext.KindBeginObject:
		return d.members(dec, target)
	}
	return errors.ErrUnsupported
}

// scalar is raw as the JSON number or boolean it stands for, or raw itself.
func scalar(kind reflect.Kind, raw jsontext.Value) jsontext.Value {
	text := strings.Trim(string(raw), `" `)
	if kind == reflect.Bool {
		if value, err := strconv.ParseBool(text); err == nil {
			return strconv.AppendBool(nil, value)
		}
		return raw
	}
	number := jsontext.Value(text)
	if number.Kind() != jsontext.KindNumber || !number.IsValid() {
		return raw
	}
	if isInteger(kind) && strings.ContainsAny(text, ".eE") {
		if value, err := strconv.ParseFloat(text, 64); err == nil && value == math.Trunc(value) {
			return strconv.AppendFloat(nil, value, 'f', -1, 64)
		}
	}
	return number
}

func (d *decoder) members(dec *jsontext.Decoder, target reflect.Value) error {
	fields, err := d.fieldsOf(target.Type())
	if err != nil {
		return err
	}
	if _, err := dec.ReadToken(); err != nil {
		return fmt.Errorf("read an object: %w", err)
	}
	object := dec.StackPointer()
	read := make([]bool, len(fields))
	for dec.PeekKind() != jsontext.KindEndObject {
		name, err := dec.ReadToken()
		if err != nil {
			return fmt.Errorf("read a member's name: %w", err)
		}
		key := name.String()
		i := slices.IndexFunc(fields, func(f field) bool { return f.name == key })
		if i < 0 {
			if err := dec.SkipValue(); err != nil {
				return fmt.Errorf("skip %s: %w", key, err)
			}
			continue
		}
		read[i] = true
		member := target.FieldByIndex(fields[i].index)
		if err := json.UnmarshalDecode(dec, member.Addr().Interface(), d.options); err != nil {
			return err //nolint:wrapcheck // Names the value it is about, which argumentError reads.
		}
		if err := fields[i].hints.check(member); err != nil {
			return &json.SemanticError{JSONPointer: object.AppendToken(key), Err: err}
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return fmt.Errorf("read an object: %w", err)
	}
	for i, f := range fields {
		if read[i] {
			continue
		}
		if f.required {
			return &json.SemanticError{JSONPointer: object.AppendToken(f.name), Err: invalidInput("Field required")}
		}
		if err := d.fill(f, target.FieldByIndex(f.index)); err != nil {
			return err
		}
	}
	return nil
}

func (h schemaHints) check(value reflect.Value) error {
	if len(h.enum) == 0 {
		return nil
	}
	switch kind := value.Kind(); {
	case kind == reflect.Pointer:
		if value.IsNil() {
			return nil
		}
		return h.check(value.Elem())
	case (kind == reflect.Slice || kind == reflect.Array) && !ownsJSON(value.Type()):
		for i := range value.Len() {
			if err := h.check(value.Index(i)); err != nil {
				return err
			}
		}
		return nil
	}
	text, err := json.Marshal(value.Interface())
	if err != nil {
		return fmt.Errorf("compare with the allowed values: %w", err)
	}
	if plain, err := jsontext.AppendUnquote(nil, text); err == nil {
		text = plain
	}
	if !slices.Contains(h.enum, string(text)) {
		return invalidInput("Input should be one of %s", strings.Join(h.enum, ", "))
	}
	return nil
}

func argumentError(name string, err error) error {
	path, message := name, err.Error()
	if semantic, ok := errors.AsType[*json.SemanticError](err); ok {
		for token := range semantic.JSONPointer.Tokens() {
			path += "." + token
		}
		if semantic.GoType != nil {
			message = "Input should be a valid " + typeName(semantic.GoType)
		}
	}
	if invalid, ok := errors.AsType[invalidInputError](err); ok {
		message = invalid.message
	}
	return invalidInput("invalid argument %s: %s", path, message)
}

func typeName(t reflect.Type) string {
	kind := t.Kind()
	switch {
	case timeFormat(t) == "date":
		return "date"
	case timeFormat(t) != "":
		return "datetime"
	case ownsJSON(t):
		return t.String()
	case kind == reflect.Bool:
		return "boolean"
	case isInteger(kind):
		return "integer"
	case isFloat(kind):
		return "number"
	case kind == reflect.Slice, kind == reflect.Array:
		return "list"
	case kind == reflect.Map, kind == reflect.Struct:
		return "object"
	}
	return kind.String()
}
