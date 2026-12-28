package lazycloud

import (
	"context"
	jsonv1 "encoding/json"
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
	"time"
)

type callArguments struct {
	Args   []jsontext.Value          `json:"args"`
	Kwargs map[string]jsontext.Value `json:"kwargs"`
	query  map[string][]string
}

type invalidInputError struct {
	message string
	passing bool
}

func (e invalidInputError) Error() string { return e.message }

// refusalOf is the runner's own refusal of a call's arguments, which arrives
// bare; an error of a handler may wrap the refusal of a call it made.
func refusalOf(err error) (invalidInputError, bool) {
	refused, ok := err.(invalidInputError) //nolint:errorlint // A wrapped one is another call's.
	return refused, ok
}

func invalidInput(format string, args ...any) error {
	return invalidInputError{message: fmt.Sprintf(format, args...)}
}

type handlerCall func(context.Context, callArguments) (any, error)

func callOf[In, Out any](handler func(context.Context, In) (Out, error)) handlerCall {
	d := newDecoder()
	return func(ctx context.Context, arguments callArguments) (any, error) {
		var in In
		if err := d.bind(ctx, arguments, reflect.ValueOf(&in).Elem()); err != nil {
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
	fields sync.Map // reflect.Type to []field
}

func newDecoder() *decoder { return &decoder{} }

func (d *decoder) options(ctx context.Context) json.Options {
	return json.WithUnmarshalers(json.JoinUnmarshalers(
		json.UnmarshalFromFunc(func(dec *jsontext.Decoder, v any) error { return d.value(ctx, dec, v) }),
		json.UnmarshalFromFunc(exactNumber),
	))
}

func resultValues() json.Options {
	return json.WithUnmarshalers(json.JoinUnmarshalers(
		json.UnmarshalFromFunc(exactNumber),
		json.UnmarshalFromFunc(anyTime),
	))
}

func anyTime(dec *jsontext.Decoder, into *time.Time) error {
	if dec.PeekKind() != jsontext.KindString {
		return errors.ErrUnsupported
	}
	raw, err := dec.ReadValue()
	if err != nil {
		return fmt.Errorf("read a time: %w", err)
	}
	read, err := readTime(raw, time.RFC3339Nano, wallClock)
	*into = read
	return err
}

func exactNumber(dec *jsontext.Decoder, into *any) error {
	if dec.PeekKind() != jsontext.KindNumber {
		return errors.ErrUnsupported
	}
	raw, err := dec.ReadValue()
	if err != nil {
		return fmt.Errorf("read a number: %w", err)
	}
	if number := new(float64); json.Unmarshal(raw, number) == nil && (math.Abs(*number) < 1<<53 || strings.ContainsAny(string(raw), ".eE")) {
		*into = *number
		return nil
	}
	*into = jsonv1.Number(raw)
	return nil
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

func byPosition(fields []field, values []jsontext.Value) (map[string]jsontext.Value, error) {
	if slices.ContainsFunc(fields, func(f field) bool { return f.place != placeByName }) {
		fields = slices.DeleteFunc(slices.Clone(fields), func(f field) bool { return f.place == placeByName })
	}
	named := map[string]jsontext.Value{}
	for _, f := range fields {
		if len(values) == 0 {
			break
		}
		if f.place == placeRest {
			list, err := json.Marshal(values)
			if err != nil {
				return nil, invalidInput("invalid argument %s: %v", f.name, err)
			}
			named[f.name], values = list, nil
			break
		}
		named[f.name], values = values[0], values[1:]
	}
	if len(values) > 0 {
		return nil, invalidInput("too many positional arguments")
	}
	return named, nil
}

func (d *decoder) bind(ctx context.Context, arguments callArguments, in reflect.Value) error {
	fields, err := d.fieldsOf(in.Type())
	if err != nil {
		return err
	}
	positions, err := byPosition(fields, arguments.Args)
	if err != nil {
		return err
	}
	given := maps.Clone(arguments.Kwargs)
	if given == nil {
		given = map[string]jsontext.Value{}
	}
	for name, values := range arguments.query {
		target := reflect.TypeFor[any]()
		if i := slices.IndexFunc(fields, func(f field) bool { return f.name == name }); i >= 0 {
			target = fields[i].goType
		}
		value, err := queryArgument(target, values)
		if err != nil {
			return invalidInput("invalid argument %s: %v", name, err)
		}
		given[name] = value
	}
	for name, value := range positions {
		if _, twice := given[name]; twice {
			return invalidInput("multiple values for argument '%s'", name)
		}
		given[name] = value
	}
	for _, f := range fields {
		value, ok := given[f.name]
		delete(given, f.name)
		target := in.FieldByIndex(f.index)
		if !ok {
			if f.required {
				return invalidInput("missing a required argument: '%s'", f.name)
			}
			if err := d.fill(ctx, f, target); err != nil {
				return argumentError(f.name, err)
			}
			continue
		}
		err := json.Unmarshal(value, target.Addr().Interface(), d.options(ctx))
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

func queryArgument(t reflect.Type, values []string) (jsontext.Value, error) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	item, isList := t, (t.Kind() == reflect.Slice || t.Kind() == reflect.Array) && !ownsJSON(t)
	if isList {
		item = t.Elem()
	}
	items := make([]jsontext.Value, len(values))
	for i, value := range values {
		number := jsontext.Value(strings.TrimSpace(value))
		if !isText(item) && !isFile(item) && number.Kind() == jsontext.KindNumber && number.IsValid() {
			items[i] = number
			continue
		}
		var err error
		if items[i], err = jsontext.AppendQuote(nil, value); err != nil {
			return nil, invalidInput("Input should be UTF-8 text")
		}
	}
	if !isList && len(items) == 1 {
		return items[0], nil
	}
	return json.Marshal(items) //nolint:wrapcheck // Values checked above.
}

func (d *decoder) fill(ctx context.Context, f field, target reflect.Value) error {
	if f.fallback == nil {
		return nil
	}
	if err := json.Unmarshal(f.fallback, target.Addr().Interface(), d.options(ctx)); err != nil {
		return fmt.Errorf("its default: %w", err)
	}
	return nil
}

func (d *decoder) checkDefault(f field) error {
	target := reflect.New(f.goType).Elem()
	if err := d.fill(context.Background(), f, target); err != nil {
		return err
	}
	return f.hints.check(target)
}

func (d *decoder) value(ctx context.Context, dec *jsontext.Decoder, v any) error {
	if file, ok := v.(givenFile); ok && dec.PeekKind() != jsontext.KindNull {
		var given string
		if err := json.UnmarshalDecode(dec, &given); err != nil {
			return invalidInput("Input should be a path, a URL or base64")
		}
		return file.receive(ctx, given)
	}
	target := reflect.ValueOf(v).Elem()
	t, kind := target.Type(), target.Kind()
	if dec.PeekKind() == jsontext.KindNull && kind != reflect.Pointer && kind != reflect.Interface &&
		(!marshalsJSON(t) || timeFormat(t) != "" || isFile(t)) {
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
		return d.members(ctx, dec, target)
	}
	return errors.ErrUnsupported
}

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

func (d *decoder) members(ctx context.Context, dec *jsontext.Decoder, target reflect.Value) error {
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
		if err := json.UnmarshalDecode(dec, member.Addr().Interface(), d.options(ctx)); err != nil {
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
		if err := d.fill(ctx, f, target.FieldByIndex(f.index)); err != nil {
			return err
		}
	}
	return nil
}

func (h schemaHints) check(value reflect.Value) error {
	if len(h.enum) == 0 && h.image == nil {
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
	if file, ok := value.Interface().(ImageFile); ok {
		return h.image.check(file)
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
	invalid, ok := errors.AsType[invalidInputError](err)
	if ok {
		message = invalid.message
	}
	invalid.message = fmt.Sprintf("invalid argument %s: %s", path, message)
	return invalid
}

func typeName(t reflect.Type) string {
	kind := t.Kind()
	switch {
	case timeFormat(t) == "date":
		return "date"
	case timeFormat(t) != "":
		return "datetime"
	case isFile(t):
		return "file"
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
