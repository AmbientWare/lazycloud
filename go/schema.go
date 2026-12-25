package lazycloud

import (
	"encoding"
	jsonv1 "encoding/json"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/oapi-codegen/nullable"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

// field is one JSON member of a struct a handler takes or returns.
type field struct {
	name     string
	index    []int
	goType   reflect.Type
	required bool
	// fallback is the JSON of a `default` tag, which an absent member takes.
	fallback jsontext.Value
	hints    schemaHints
}

// schemaHints are what a `schema` tag says about a value or, on a slice, about
// each element.
type schemaHints struct {
	enum   []string
	format string
}

// structFields lists t's JSON members in order, with those of embedded structs
// in place.
func structFields(t reflect.Type) ([]field, error) {
	var fields []field
	var problems []error
	for f := range t.Fields() {
		found, err := memberFields(f)
		if err != nil {
			problems = append(problems, fmt.Errorf("field %s: %w", f.Name, err))
		}
		for _, member := range found {
			if slices.ContainsFunc(fields, func(other field) bool { return other.name == member.name }) {
				problems = append(problems, fmt.Errorf("field %s: another field is also named %q in JSON", f.Name, member.name))
			}
		}
		fields = append(fields, found...)
	}
	return fields, errors.Join(problems...)
}

func memberFields(f reflect.StructField) ([]field, error) {
	tag := f.Tag.Get("json")
	name, options, _ := strings.Cut(tag, ",")
	if tag == "-" || !f.IsExported() && !f.Anonymous {
		return nil, nil
	}
	if f.Anonymous && name == "" {
		if f.Type.Kind() != reflect.Struct || ownsJSON(f.Type) {
			return nil, errors.New("embed a plain struct, or give the field a JSON name")
		}
		fields, err := structFields(f.Type)
		for i := range fields {
			fields[i].index = append(slices.Clone(f.Index), fields[i].index...)
		}
		return fields, err
	}
	result := field{name: name, index: f.Index, goType: f.Type, required: f.Type.Kind() != reflect.Pointer}
	if name == "" {
		result.name = f.Name
	}
	for option := range strings.SplitSeq(options, ",") {
		switch option {
		case "":
		case "omitempty", "omitzero":
			result.required = false
		default:
			return nil, fmt.Errorf("the json option %q is not supported in a handler's types", option)
		}
	}
	if fallback, ok := f.Tag.Lookup("default"); ok {
		result.required = false
		result.fallback = jsontext.Value(fallback)
		if isText(f.Type) {
			var err error
			if result.fallback, err = jsontext.AppendQuote(nil, fallback); err != nil {
				return nil, fmt.Errorf("default %q: %w", fallback, err)
			}
		}
	}
	for hint := range strings.SplitSeq(f.Tag.Get("schema"), ",") {
		key, value, _ := strings.Cut(hint, "=")
		switch key {
		case "":
		case "enum":
			result.hints.enum = strings.Split(value, "|")
		case "format":
			result.hints.format = value
		default:
			return nil, fmt.Errorf("the schema tag %q is not enum=a|b or format=name", hint)
		}
	}
	return []field{result}, nil
}

// omitted is the JSON an absent optional member stands for.
func (f field) omitted() (jsonv1.RawMessage, error) {
	if f.fallback != nil {
		return f.fallback, newDecoder().checkDefault(f)
	}
	zero, err := json.Marshal(reflect.Zero(f.goType).Interface())
	if err != nil {
		return nil, fmt.Errorf("its zero value has no JSON form: %w", err)
	}
	return zero, nil
}

// ownsJSON tells whether t writes its own JSON or text form.
func ownsJSON(t reflect.Type) bool { return marshalsJSON(t) || marshalsText(t) }

func marshalsJSON(t reflect.Type) bool {
	pointer := reflect.PointerTo(t)
	return pointer.Implements(reflect.TypeFor[json.Marshaler]()) || pointer.Implements(reflect.TypeFor[json.MarshalerTo]())
}

func marshalsText(t reflect.Type) bool {
	return reflect.PointerTo(t).Implements(reflect.TypeFor[encoding.TextMarshaler]())
}

// timeFormat is the JSON Schema format of a type that holds a time, or empty.
func timeFormat(t reflect.Type) string {
	switch t {
	case reflect.TypeFor[time.Time](), reflect.TypeFor[DateTime]():
		return "date-time"
	case reflect.TypeFor[Date]():
		return "date"
	}
	return ""
}

// isText tells whether t, or what it points to, is a string in JSON.
func isText(t reflect.Type) bool {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return timeFormat(t) != "" || !marshalsJSON(t) && (marshalsText(t) || t.Kind() == reflect.String)
}

func isBytes(t reflect.Type) bool {
	return (t.Kind() == reflect.Slice || t.Kind() == reflect.Array) && t.Elem().Kind() == reflect.Uint8 && !ownsJSON(t)
}

func isInteger(kind reflect.Kind) bool { return kind >= reflect.Int && kind <= reflect.Uint64 }

func isFloat(kind reflect.Kind) bool { return kind == reflect.Float32 || kind == reflect.Float64 }

type jsonSchema = map[string]any

// schemaBuilder collects the struct types one schema refers to.
type schemaBuilder struct {
	names      map[reflect.Type]string
	defs       jsonSchema
	references map[string]int
}

// schemaOf is the JSON Schema (2020-12) of the values t holds.
func schemaOf(t reflect.Type) (jsonv1.RawMessage, error) {
	schema, err := schemaWith(t, schemaHints{})
	if err != nil {
		return nil, err
	}
	return encodeSchema(schema)
}

func schemaWith(t reflect.Type, hints schemaHints) (jsonSchema, error) {
	b := schemaBuilder{names: map[reflect.Type]string{}, defs: jsonSchema{}, references: map[string]int{}}
	schema, err := b.value(t, hints)
	if err != nil {
		return nil, err
	}
	if name := b.names[t]; name != "" && b.references[name] == 1 {
		schema = b.defs[name].(jsonSchema)
		delete(b.defs, name)
	}
	if len(b.defs) > 0 {
		schema["$defs"] = b.defs
	}
	return schema, nil
}

// encodeSchema sorts object keys, so a schema is the same text on every run.
func encodeSchema(schema jsonSchema) (jsonv1.RawMessage, error) {
	encoded, err := jsonv1.Marshal(schema)
	if err != nil {
		return nil, fmt.Errorf("encode the JSON Schema: %w", err)
	}
	return encoded, nil
}

func (b *schemaBuilder) value(t reflect.Type, hints schemaHints) (jsonSchema, error) {
	kind := t.Kind()
	switch {
	case kind == reflect.Pointer:
		inner, err := b.value(t.Elem(), hints)
		return jsonSchema{"anyOf": []jsonSchema{inner, {"type": "null"}}}, err
	case isBytes(t):
		return nil, errors.New("bytes cannot be sent as JSON; put a file in a volume and pass its path")
	case (kind == reflect.Slice || kind == reflect.Array) && !ownsJSON(t):
		items, err := b.value(t.Elem(), hints)
		schema := jsonSchema{"type": "array", "items": items}
		if kind == reflect.Array {
			schema["minItems"], schema["maxItems"] = t.Len(), t.Len()
		}
		return schema, err
	}
	schema, err := b.plain(t)
	if err != nil || len(hints.enum) == 0 && hints.format == "" {
		return schema, err
	}
	return schema, hints.apply(schema)
}

func (h schemaHints) apply(schema jsonSchema) error {
	kind := schema["type"]
	if kind != "string" && kind != "integer" && kind != "number" {
		return errors.New("a schema tag describes text or a number")
	}
	if h.format != "" {
		schema["format"] = h.format
	}
	var enum []jsontext.Value
	for _, value := range h.enum {
		encoded := jsontext.Value(value)
		if kind == "string" {
			var err error
			if encoded, err = jsontext.AppendQuote(nil, value); err != nil {
				return fmt.Errorf("enum value %q: %w", value, err)
			}
		} else if encoded.Kind() != jsontext.KindNumber || !encoded.IsValid() {
			return fmt.Errorf("enum value %q is not a number", value)
		}
		enum = append(enum, encoded)
	}
	if enum != nil {
		schema["enum"] = enum
	}
	return nil
}

func (b *schemaBuilder) plain(t reflect.Type) (jsonSchema, error) {
	kind := t.Kind()
	switch {
	case timeFormat(t) != "":
		return jsonSchema{"type": "string", "format": timeFormat(t)}, nil
	case t == reflect.TypeFor[uuid.UUID]():
		return jsonSchema{"type": "string", "format": "uuid"}, nil
	case t == reflect.TypeFor[time.Duration]():
		return nil, errors.New("a time.Duration has no JSON form; use a number of seconds")
	case marshalsJSON(t), kind == reflect.Interface && t.NumMethod() == 0:
		return jsonSchema{}, nil
	case marshalsText(t), kind == reflect.String:
		return jsonSchema{"type": "string"}, nil
	case kind == reflect.Bool:
		return jsonSchema{"type": "boolean"}, nil
	case isInteger(kind):
		return jsonSchema{"type": "integer"}, nil
	case isFloat(kind):
		return jsonSchema{"type": "number"}, nil
	case kind == reflect.Map:
		return b.object(t)
	case kind == reflect.Struct && t.Name() == "":
		return b.members(t)
	case kind == reflect.Struct:
		return b.reference(t)
	}
	return nil, fmt.Errorf("%s cannot be sent as JSON; use JSON types or a struct of them", t)
}

func (b *schemaBuilder) object(t reflect.Type) (jsonSchema, error) {
	if key := t.Key(); key.Kind() != reflect.String && !isInteger(key.Kind()) && !marshalsText(key) {
		return nil, fmt.Errorf("a %s cannot be a key of a JSON object", key)
	}
	values, err := b.value(t.Elem(), schemaHints{})
	schema := jsonSchema{"type": "object", "additionalProperties": values}
	if len(values) == 0 {
		schema["additionalProperties"] = true
	}
	return schema, err
}

func (b *schemaBuilder) reference(t reflect.Type) (jsonSchema, error) {
	name := b.names[t]
	if name == "" {
		name = b.newName(t)
		b.names[t] = name
		members, err := b.members(t)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", t, err)
		}
		members["title"] = name
		b.defs[name] = members
	}
	b.references[name]++
	return jsonSchema{"$ref": "#/$defs/" + name}, nil
}

var notInName = regexp.MustCompile(`[^A-Za-z0-9_]+`)

func (b *schemaBuilder) newName(t reflect.Type) string {
	base := notInName.ReplaceAllString(t.Name(), "_")
	name := base
	for n := 2; slices.Contains(slices.Collect(maps.Values(b.names)), name); n++ {
		name = fmt.Sprintf("%s%d", base, n)
	}
	return name
}

func (b *schemaBuilder) members(t reflect.Type) (jsonSchema, error) {
	fields, err := structFields(t)
	problems := []error{err}
	properties := jsonSchema{}
	required := []string{}
	for _, f := range fields {
		property, err := b.value(f.goType, f.hints)
		if err == nil && !f.required {
			property["default"], err = f.omitted()
		}
		if err != nil {
			problems = append(problems, fmt.Errorf("field %s: %w", f.name, err))
			continue
		}
		properties[f.name] = property
		if f.required {
			required = append(required, f.name)
		}
	}
	schema := jsonSchema{"type": "object", "properties": properties}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema, errors.Join(problems...)
}

// clientContract is what callers in every language read about a handler: In's
// fields as its parameters and, through describeResult, Out as its result.
func clientContract(in, out reflect.Type, describeResult func(reflect.Type) (jsonv1.RawMessage, error)) (*api.ClientContract, error) {
	contract := &api.ClientContract{Parameters: []api.ClientParameter{}}
	var problems []error
	if in.Kind() != reflect.Struct || ownsJSON(in) {
		problems = append(problems, fmt.Errorf("its input is a %s; use a struct whose fields are the parameters, or None", in))
	} else {
		fields, err := structFields(in)
		problems = append(problems, err)
		for _, f := range fields {
			parameter, err := clientParameter(f)
			if err != nil {
				problems = append(problems, fmt.Errorf("parameter %s: %w", f.name, err))
			}
			contract.Parameters = append(contract.Parameters, parameter)
		}
	}
	result, err := describeResult(out)
	if err != nil {
		problems = append(problems, fmt.Errorf("its result: %w", err))
	}
	contract.ReturnSchema = result
	return contract, errors.Join(problems...)
}

func clientParameter(f field) (api.ClientParameter, error) {
	parameter := api.ClientParameter{Name: f.name, Required: f.required, Kind: api.Either}
	schema, err := schemaWith(f.goType, f.hints)
	if err != nil {
		return parameter, err
	}
	if parameter.JSONSchema, err = encodeSchema(schema); err != nil {
		return parameter, err
	}
	if f.required {
		return parameter, nil
	}
	omitted, err := f.omitted()
	if err != nil {
		return parameter, err
	}
	parameter.Default = nullable.NewNullableWithValue(omitted)
	return parameter, nil
}

func resultSchema(out reflect.Type) (jsonv1.RawMessage, error) {
	if out == reflect.TypeFor[None]() {
		return jsonv1.RawMessage(`{"type":"null"}`), nil
	}
	return schemaOf(out)
}

// responseSchema is an endpoint's result: bytes are its response body, and a
// Reply is described by its body.
func responseSchema(out reflect.Type) (jsonv1.RawMessage, error) {
	if out.Kind() == reflect.Struct && out.Implements(reflect.TypeFor[replier]()) {
		body, _ := out.FieldByName("Body")
		out = body.Type
	}
	if isBytes(out) {
		return jsonv1.RawMessage(`{"type":"string","format":"binary"}`), nil
	}
	return resultSchema(out)
}
