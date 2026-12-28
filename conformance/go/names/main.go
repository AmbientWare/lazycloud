// Prints the public names of the Go SDK in the form names.json has them.
package main

import (
	"encoding/json/v2"
	"fmt"
	"go/ast"
	"go/build"
	"go/doc"
	"go/parser"
	"go/token"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type object struct {
	New    []string `json:"new"`
	Fields []string `json:"fields"`
	// Reads are methods that take nothing, context included: what a language
	// with properties may have as a field.
	Reads   []string            `json:"reads"`
	Methods map[string][]string `json:"methods"`
}

type surface struct {
	Objects   map[string]object   `json:"objects"`
	Functions map[string][]string `json:"functions"`
	Aliases   map[string]string   `json:"aliases"`
	Enums     map[string][]string `json:"enums"`
	Errors    map[string][]string `json:"errors"`
	Constants []string            `json:"constants"`
	// Optional is false: a Go declaration does not say which arguments may be
	// left out.
	Optional bool `json:"optional"`
}

type sdk struct {
	types map[string]*doc.Type
	// given are the structs a caller receives, or puts in another value.
	given map[string]bool
	// passed are the structs that are themselves an argument.
	passed map[string]bool
}

func main() {
	found, err := read(filepath.Join("..", "..", "go"))
	if err == nil {
		err = json.MarshalWrite(os.Stdout, found)
	}
	if err != nil {
		log.Fatal(err)
	}
}

func read(directory string) (surface, error) {
	source, err := build.ImportDir(directory, 0)
	if err != nil {
		return surface{}, fmt.Errorf("find the SDK's files: %w", err)
	}
	fileset := token.NewFileSet()
	var files []*ast.File
	for _, name := range source.GoFiles {
		file, err := parser.ParseFile(fileset, filepath.Join(directory, name), nil, parser.SkipObjectResolution)
		if err != nil {
			return surface{}, fmt.Errorf("parse the SDK: %w", err)
		}
		files = append(files, file)
	}
	promote(files)
	pkg, err := doc.NewFromFiles(fileset, files, "lazycloud")
	if err != nil {
		return surface{}, fmt.Errorf("read the SDK: %w", err)
	}
	s := sdk{types: map[string]*doc.Type{}, given: map[string]bool{}, passed: map[string]bool{}}
	for _, t := range pkg.Types {
		s.types[t.Name] = t
	}
	s.sortStructs(pkg)
	return s.describe(pkg), nil
}

// promote gives each public struct the fields of the private structs it embeds,
// which go/doc leaves out.
func promote(files []*ast.File) {
	structs := map[string]*ast.StructType{}
	for _, file := range files {
		for node := range ast.Preorder(file) {
			if spec, ok := node.(*ast.TypeSpec); ok {
				if declared, ok := spec.Type.(*ast.StructType); ok {
					structs[spec.Name.Name] = declared
				}
			}
		}
	}
	var fields func(*ast.StructType) []*ast.Field
	fields = func(declared *ast.StructType) []*ast.Field {
		found := slices.Clone(declared.Fields.List)
		for _, field := range declared.Fields.List {
			part := base(field.Type)
			if inner := structs[part]; inner != nil && len(field.Names) == 0 && !token.IsExported(part) {
				found = append(found, fields(inner)...)
			}
		}
		return found
	}
	for name, declared := range structs {
		if token.IsExported(name) {
			declared.Fields.List = fields(declared)
		}
	}
}

func (s sdk) describe(pkg *doc.Package) surface {
	found := surface{
		Objects: map[string]object{}, Functions: map[string][]string{}, Aliases: map[string]string{},
		Enums: map[string][]string{}, Errors: map[string][]string{},
	}
	functions := slices.Clone(pkg.Funcs)
	for _, group := range slices.Concat(pkg.Consts, pkg.Vars) {
		for _, name := range group.Names {
			found.Constants = append(found.Constants, snake(name))
		}
	}
	for _, t := range pkg.Types {
		name, spec := snake(t.Name), specOf(t)
		switch {
		case spec.Assign.IsValid():
			found.Aliases[name] = snake(base(spec.Type))
		case len(t.Consts) > 0:
			found.Enums[name] = values(t)
		case s.isError(t.Name):
			found.Errors[name] = s.describeType(t.Name).New[1:]
		case !s.isOptions(t.Name):
			found.Objects[name] = s.describeType(t.Name)
		}
		for _, function := range t.Funcs {
			if function.Name != "New"+t.Name {
				functions = append(functions, function)
			}
		}
	}
	for _, function := range functions {
		name := function.Name
		if results := function.Decl.Type.Results; results != nil && isContext(results.List[0].Type) {
			name = strings.TrimPrefix(name, "With")
		}
		found.Functions[snake(name)] = s.arguments(function.Decl.Type)
	}
	return found
}

func (s sdk) sortStructs(pkg *doc.Package) {
	give := func(node ast.Node) {
		ast.Inspect(node, func(node ast.Node) bool {
			if name, ok := node.(*ast.Ident); ok {
				s.given[name.Name] = true
			}
			return true
		})
	}
	sortFunction := func(function *ast.FuncType) {
		if function.Results != nil {
			give(function.Results)
		}
		for _, parameter := range function.Params.List {
			if name, ok := parameter.Type.(*ast.Ident); ok {
				s.passed[name.Name] = true
			} else {
				give(parameter.Type)
			}
		}
	}
	functions := slices.Clone(pkg.Funcs)
	for _, t := range pkg.Types {
		functions = append(append(functions, t.Funcs...), t.Methods...)
		declared, isStruct := specOf(t).Type.(*ast.StructType)
		if !isStruct {
			give(specOf(t).Type)
			continue
		}
		for _, field := range declared.Fields.List {
			if len(field.Names) > 0 {
				give(field.Type)
			}
		}
	}
	for _, function := range functions {
		sortFunction(function.Decl.Type)
	}
	for changed := true; changed; {
		changed = false
		for name := range s.types {
			for _, part := range s.embedded(name) {
				if s.isOptions(name) && !s.passed[part] {
					s.passed[part], changed = true, true
				}
			}
		}
	}
}

// isOptions is whether a struct only carries the named arguments of a call.
func (s sdk) isOptions(name string) bool {
	return s.isPassed(name) && !s.given[name]
}

func (s sdk) isPassed(name string) bool {
	t, ours := s.types[name]
	if !ours || !s.passed[name] || len(t.Methods) > 0 {
		return false
	}
	_, isStruct := specOf(t).Type.(*ast.StructType)
	return isStruct
}

func (s sdk) isError(name string) bool {
	return slices.ContainsFunc(s.types[name].Methods, func(m *doc.Func) bool { return m.Name == "Error" })
}

func (s sdk) embedded(name string) []string {
	var parts []string
	if declared, ok := specOf(s.types[name]).Type.(*ast.StructType); ok {
		for _, field := range declared.Fields.List {
			if part := base(field.Type); len(field.Names) == 0 && s.types[part] != nil {
				parts = append(parts, part)
			}
		}
	}
	return parts
}

func (s sdk) describeType(name string) object {
	t := s.types[name]
	found := object{New: append([]string{"*"}, s.fields(name)...), Methods: map[string][]string{}}
	for _, function := range t.Funcs {
		if function.Name == "New"+name {
			found.Fields, found.New = found.New[1:], s.arguments(function.Decl.Type)
		}
	}
	for _, part := range s.embedded(name) {
		inherited := s.describeType(part)
		found.Reads = append(found.Reads, inherited.Reads...)
		for method, arguments := range inherited.Methods {
			found.Methods[method] = arguments
		}
	}
	for _, method := range t.Methods {
		takes := method.Decl.Type.Params.List
		switch method.Name {
		case "String", "Error", "Is", "Unwrap", "MarshalJSON", "UnmarshalJSON":
		case "Err":
			found.Fields = append(found.Fields, "error")
		default:
			if len(takes) == 0 {
				found.Reads = append(found.Reads, snake(method.Name))
			} else {
				found.Methods[snake(method.Name)] = s.arguments(method.Decl.Type)
			}
		}
	}
	return found
}

func (s sdk) fields(name string) []string {
	var found []string
	declared, isStruct := specOf(s.types[name]).Type.(*ast.StructType)
	if !isStruct {
		return nil
	}
	for _, field := range declared.Fields.List {
		if part := base(field.Type); len(field.Names) == 0 {
			if s.types[part] != nil {
				found = append(found, s.fields(part)...)
			}
			continue
		}
		var tag string
		if field.Tag != nil {
			text, _ := strconv.Unquote(field.Tag.Value)
			tag, _, _ = strings.Cut(reflect.StructTag(text).Get("json"), ",")
		}
		for _, declared := range field.Names {
			switch {
			case !declared.IsExported():
			case tag != "":
				found = append(found, tag)
			case declared.Name != "Err":
				found = append(found, snake(declared.Name))
			case !s.isError(name):
				found = append(found, "error")
			}
		}
	}
	return found
}

// arguments are in order; those after "*" are given by name.
func (s sdk) arguments(function *ast.FuncType) []string {
	arguments, named := []string{}, []string{}
	for _, parameter := range function.Params.List {
		if isContext(parameter.Type) {
			continue
		}
		if base, ok := parameter.Type.(*ast.Ident); ok && s.isPassed(base.Name) {
			named = append(named, s.fields(base.Name)...)
			continue
		}
		for _, name := range parameter.Names {
			argument := snake(name.Name)
			untyped, _ := parameter.Type.(*ast.Ident)
			if name.Name == "in" || name.Name == "args" && untyped != nil && untyped.Name == "any" {
				argument = "input"
			}
			if _, ok := parameter.Type.(*ast.Ellipsis); ok {
				argument = "*" + argument
			}
			arguments = append(arguments, argument)
		}
	}
	if len(named) > 0 {
		arguments = append(append(arguments, "*"), named...)
	}
	return arguments
}

func values(t *doc.Type) []string {
	var found []string
	for _, group := range t.Consts {
		for _, spec := range group.Decl.Specs {
			for _, value := range spec.(*ast.ValueSpec).Values {
				if literal, ok := value.(*ast.BasicLit); ok {
					text, _ := strconv.Unquote(literal.Value)
					found = append(found, text)
				}
			}
		}
	}
	return found
}

func specOf(t *doc.Type) *ast.TypeSpec { return t.Decl.Specs[0].(*ast.TypeSpec) }

func base(expression ast.Expr) string {
	switch e := expression.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.StarExpr:
		return base(e.X)
	case *ast.IndexExpr:
		return base(e.X)
	case *ast.IndexListExpr:
		return base(e.X)
	}
	return ""
}

func isContext(expression ast.Expr) bool {
	selector, ok := expression.(*ast.SelectorExpr)
	return ok && selector.Sel.Name == "Context"
}

func snake(name string) string {
	for _, word := range []string{"URLs", "IDs", "ETag", "GiB", "MiB"} {
		name = strings.ReplaceAll(name, word, word[:1]+strings.ToLower(word[1:]))
	}
	name = regexp.MustCompile(`([a-z0-9])([A-Z])`).ReplaceAllString(name, "${1}_$2")
	return strings.ToLower(regexp.MustCompile(`([A-Z])([A-Z][a-z])`).ReplaceAllString(name, "${1}_$2"))
}
