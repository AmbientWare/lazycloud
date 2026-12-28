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

	"github.com/oapi-codegen/nullable"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

type field struct {
	name     string
	index    []int
	goType   reflect.Type
	required bool
	omitted  bool
	fallback jsontext.Value
	hints    schemaHints
	place    argumentPlace
}

type argumentPlace string

const (
	placeByName     argumentPlace = ""
	placeByPosition argumentPlace = "position"
	placeRest       argumentPlace = "rest"
)

type schemaHints struct {
	enum   []string
	format string
	image  *imageLimits
}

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
	if !f.IsExported() && name != "" {
		return nil, fmt.Errorf("JSON leaves out an embedded type that is not exported when it has the name %q; export the type or drop the name", name)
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
	result.place = argumentPlace(f.Tag.Get("args"))
	switch result.place {
	case placeByName, placeByPosition, placeRest:
	default:
		return nil, fmt.Errorf("the args tag %q is not position or rest", result.place)
	}
	if result.place == placeRest {
		result.required = false
	}
	if name == "" {
		result.name = f.Name
	}
	for option := range strings.SplitSeq(options, ",") {
		switch option {
		case "":
		case "omitempty", "omitzero":
			result.required, result.omitted = false, true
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
		case "allowed_formats", "min_size", "max_size":
			if result.hints.image == nil {
				result.hints.image = &imageLimits{}
			}
			if err := result.hints.image.read(key, value); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("the schema tag %q is not enum=a|b or format=name, nor allowed_formats=png|webp, min_size=16x16 or max_size=4096x4096 on an ImageFile", hint)
		}
	}
	return []field{result}, nil
}

func (f field) absent() (jsonv1.RawMessage, error) {
	if f.fallback != nil {
		return f.fallback, newDecoder().checkDefault(f)
	}
	zero, err := json.Marshal(reflect.Zero(f.goType).Interface())
	if err != nil {
		return nil, fmt.Errorf("its zero value has no JSON form: %w", err)
	}
	return zero, nil
}

func ownsJSON(t reflect.Type) bool { return marshalsJSON(t) || marshalsText(t) }

func marshalsJSON(t reflect.Type) bool {
	pointer := reflect.PointerTo(t)
	return pointer.Implements(reflect.TypeFor[json.Marshaler]()) || pointer.Implements(reflect.TypeFor[json.MarshalerTo]())
}

func marshalsText(t reflect.Type) bool {
	return reflect.PointerTo(t).Implements(reflect.TypeFor[encoding.TextMarshaler]())
}

func timeFormat(t reflect.Type) string {
	switch t {
	case reflect.TypeFor[time.Time]():
		return "date-time"
	case reflect.TypeFor[DateTime]():
		return "date-time-local"
	case reflect.TypeFor[Date]():
		return "date"
	}
	return ""
}

func isText(t reflect.Type) bool {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return timeFormat(t) != "" || !marshalsJSON(t) && (marshalsText(t) || t.Kind() == reflect.String)
}

func isBytes(t reflect.Type) bool {
	return (t.Kind() == reflect.Slice || t.Kind() == reflect.Array) && t.Elem().Kind() == reflect.Uint8 && !ownsJSON(t)
}

// isUUID covers the UUID types of the standard library and of the packages
// programs used before it had one.
func isUUID(t reflect.Type) bool {
	return t.Name() == "UUID" && t.ConvertibleTo(reflect.TypeFor[[16]byte]()) && marshalsText(t)
}

func isInteger(kind reflect.Kind) bool { return kind >= reflect.Int && kind <= reflect.Uint64 }

func isFloat(kind reflect.Kind) bool { return kind == reflect.Float32 || kind == reflect.Float64 }

var (
	errBytes        = errors.New("bytes cannot be sent as JSON; put a file in a volume and pass its path")
	errBytesInCalls = errors.New("a []byte has no JSON form; pass text as a string and a file as a lazycloud.File")
)

func refusingBytes(refusal error) *json.Marshalers {
	return json.MarshalToFunc(func(_ *jsontext.Encoder, value any) error {
		if isBytes(reflect.TypeOf(value).Elem()) {
			return refusal
		}
		return errors.ErrUnsupported
	})
}

type jsonSchema = map[string]any

type schemaBuilder struct {
	names      map[reflect.Type]string
	defs       jsonSchema
	references map[string]int
	result     bool
	taskless   bool
}

// schemaOfResult describes what a handler returns. A File in it is saved as
// an artifact of the handler's task, so without a task it is refused.
func schemaOfResult(t reflect.Type, hasTask bool) (jsonv1.RawMessage, error) {
	b := newSchemaBuilder()
	b.result, b.taskless = true, !hasTask
	schema, err := b.whole(t, schemaHints{})
	if err != nil {
		return nil, err
	}
	return encodeSchema(schema)
}

func newSchemaBuilder() *schemaBuilder {
	return &schemaBuilder{names: map[reflect.Type]string{}, defs: jsonSchema{}, references: map[string]int{}}
}

func (b *schemaBuilder) whole(t reflect.Type, hints schemaHints) (jsonSchema, error) {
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
		return nil, errBytes
	case (kind == reflect.Slice || kind == reflect.Array) && !ownsJSON(t):
		items, err := b.value(t.Elem(), hints)
		schema := jsonSchema{"type": "array", "items": items}
		if kind == reflect.Array {
			schema["minItems"], schema["maxItems"] = t.Len(), t.Len()
		}
		return schema, err
	}
	if hints.image != nil && t != reflect.TypeFor[ImageFile]() {
		return nil, errors.New("allowed_formats, min_size and max_size in a schema tag describe an ImageFile")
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
	case isUUID(t):
		return jsonSchema{"type": "string", "format": "uuid"}, nil
	case t == reflect.TypeFor[time.Duration]():
		return nil, errors.New("a time.Duration has no JSON form; use a number of seconds")
	case isFile(t) && b.taskless:
		return nil, errFileWithoutTask
	case t == reflect.TypeFor[File]():
		return jsonSchema{"type": "string", "format": "binary"}, nil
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
		if b.result && f.omitted {
			// What a result leaves out is always the zero value.
			f.fallback = nil
		}
		property, err := b.value(f.goType, f.hints)
		if err == nil && !f.required {
			property["default"], err = f.absent()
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

func clientContract(in, out reflect.Type, describeResult func(reflect.Type) (jsonv1.RawMessage, error)) (*api.ClientContract, error) {
	contract := &api.ClientContract{Parameters: []api.ClientParameter{}}
	var problems []error
	if in.Kind() != reflect.Struct || ownsJSON(in) {
		problems = append(problems, fmt.Errorf("its input is a %s; use a struct whose fields are the parameters, or None", in))
	} else {
		fields, err := structFields(in)
		problems = append(problems, err)
		fields, err = inCallOrder(fields)
		problems = append(problems, err)
		for _, f := range fields {
			parameter, err := clientParameter(f)
			if err == nil && parameter.Kind == api.Either && fields[0].place != placeByName {
				parameter.Kind = api.Keyword
			}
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

func inCallOrder(fields []field) ([]field, error) {
	var placed, named []field
	for _, f := range fields {
		switch {
		case f.place == placeByName:
			named = append(named, f)
		case len(placed) > 0 && placed[len(placed)-1].place == placeRest:
			return nil, fmt.Errorf("parameter %s: the field tagged args:\"rest\" before it takes every position left", f.name)
		case f.place == placeRest && (f.goType.Kind() != reflect.Slice || ownsJSON(f.goType)):
			return nil, fmt.Errorf("parameter %s: a field tagged args:\"rest\" is a slice, not a %s", f.name, f.goType)
		default:
			placed = append(placed, f)
		}
	}
	return slices.Concat(placed, named), nil
}

func clientParameter(f field) (api.ClientParameter, error) {
	parameter := api.ClientParameter{Name: f.name, Required: f.required, Kind: api.Either}
	described := f.goType
	switch f.place {
	case placeByName:
	case placeByPosition:
		parameter.Kind = api.Positional
	case placeRest:
		parameter.Kind, parameter.Required, described = api.RestPositional, true, f.goType.Elem()
	}
	schema, err := newSchemaBuilder().whole(described, f.hints)
	if err != nil {
		return parameter, err
	}
	if parameter.JSONSchema, err = encodeSchema(schema); err != nil {
		return parameter, err
	}
	if parameter.Required {
		return parameter, nil
	}
	absent, err := f.absent()
	if err != nil {
		return parameter, err
	}
	parameter.Default = nullable.NewNullableWithValue(absent)
	return parameter, nil
}

func taskResultSchema(out reflect.Type) (jsonv1.RawMessage, error) { return resultSchema(out, true) }

func resultSchema(out reflect.Type, hasTask bool) (jsonv1.RawMessage, error) {
	if out == reflect.TypeFor[None]() {
		return jsonv1.RawMessage(`{"type":"null"}`), nil
	}
	return schemaOfResult(out, hasTask)
}

func responseSchema(out reflect.Type) (jsonv1.RawMessage, error) {
	if out.Kind() == reflect.Pointer && out.Implements(reflect.TypeFor[replier]()) {
		return nil, fmt.Errorf("return %s itself, not a pointer to it", out.Elem())
	}
	if out.Kind() == reflect.Struct && out.Implements(reflect.TypeFor[replier]()) {
		body, _ := out.FieldByName("Body")
		out = body.Type
	}
	if isBytes(out) {
		return jsonv1.RawMessage(`{"type":"string","format":"binary"}`), nil
	}
	return resultSchema(out, false)
}
