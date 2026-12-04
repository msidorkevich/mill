// Package jsondoc lists the field set of a JSON document type so that tests can pin it
// with a golden file and catch an incompatible change of a versioned document.
package jsondoc

import (
	"encoding"
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"time"
)

var (
	marshalerType     = reflect.TypeFor[json.Marshaler]()
	textMarshalerType = reflect.TypeFor[encoding.TextMarshaler]()
	timeType          = reflect.TypeFor[time.Time]()
)

// Fields walks the type of v and returns one sorted line per JSON key path:
// "<schema> <path> <type>[,omitempty]". Paths use ".name" for object keys, "[]" for
// slice and array elements and "{}" for map values; the root itself is not listed. Types
// are object, array, map, string, number, bool, raw (json.RawMessage, interfaces and other
// json.Marshalers) and null (a nil v or a kind encoding/json cannot encode). The walk
// follows encoding/json: json tags with "-", omitempty and the string option, unexported
// fields skipped, embedded structs flattened and pointers dereferenced. A type that
// implements json.Marshaler or encoding.TextMarshaler is a leaf. Recursion stops when a
// struct type repeats along the current path: the repeated field is listed as object.
func Fields(schema string, v any) []string {
	w := walker{schema: schema}
	if v == nil {
		return nil
	}
	w.walk("", reflect.TypeOf(v), nil)
	sort.Strings(w.lines)
	return w.lines
}

type walker struct {
	schema string
	lines  []string
}

func (w *walker) add(path, typ string, omitempty bool) {
	if omitempty {
		typ += ",omitempty"
	}
	w.lines = append(w.lines, w.schema+" "+path+" "+typ)
}

// walk lists the children of a value of type t found at path. seen holds the struct
// types along the path.
func (w *walker) walk(path string, t reflect.Type, seen []reflect.Type) {
	t = deref(t)
	if k := kind(t); k != "object" && k != "array" && k != "map" {
		return
	}
	switch t.Kind() {
	case reflect.Struct:
		seen = append(seen, t)
		for _, f := range structFields(t) {
			p := path + "." + f.name
			typ := kind(f.typ)
			if f.quoted && quotable(f.typ) {
				typ = "string"
			}
			w.add(p, typ, f.omitempty)
			if repeats(deref(f.typ), seen) {
				continue
			}
			w.walk(p, f.typ, seen)
		}
	case reflect.Slice, reflect.Array:
		w.element(path+"[]", t.Elem(), seen)
	case reflect.Map:
		w.element(path+"{}", t.Elem(), seen)
	}
}

func (w *walker) element(path string, t reflect.Type, seen []reflect.Type) {
	w.add(path, kind(t), false)
	if repeats(deref(t), seen) {
		return
	}
	w.walk(path, t, seen)
}

func repeats(t reflect.Type, seen []reflect.Type) bool {
	if t.Kind() != reflect.Struct || leaf(t) != "" {
		return false
	}
	for _, s := range seen {
		if s == t {
			return true
		}
	}
	return false
}

func deref(t reflect.Type) reflect.Type {
	for t.Kind() == reflect.Pointer && leaf(t) == "" {
		t = t.Elem()
	}
	return t
}

// leaf returns the JSON type of a type that marshals itself, or "".
func leaf(t reflect.Type) string {
	if t == timeType {
		return "string"
	}
	pt := t
	if t.Kind() != reflect.Pointer {
		pt = reflect.PointerTo(t)
	}
	switch {
	case t.Kind() == reflect.Interface:
		return ""
	case t.Implements(textMarshalerType) || pt.Implements(textMarshalerType):
		return "string"
	case t.Implements(marshalerType) || pt.Implements(marshalerType):
		return "raw"
	}
	return ""
}

// kind returns the JSON type of t.
func kind(t reflect.Type) string {
	t = deref(t)
	if l := leaf(t); l != "" {
		return l
	}
	switch t.Kind() {
	case reflect.Struct:
		return "object"
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 && leaf(t.Elem()) == "" {
			return "string" // encoding/json writes []byte as base64
		}
		return "array"
	case reflect.Array:
		return "array"
	case reflect.Map:
		return "map"
	case reflect.String:
		return "string"
	case reflect.Bool:
		return "bool"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
		return "number"
	case reflect.Interface:
		return "raw"
	}
	return "null"
}

// quotable reports whether the string tag option applies to t.
func quotable(t reflect.Type) bool {
	t = deref(t)
	if leaf(t) != "" {
		return false
	}
	switch kind(t) {
	case "string", "number", "bool":
		return t.Kind() != reflect.Slice
	}
	return false
}

type field struct {
	name      string
	typ       reflect.Type
	omitempty bool
	quoted    bool
	tagged    bool
	depth     int
}

// structFields returns the JSON fields of struct type t after flattening embedded structs
// and resolving name conflicts the way encoding/json does: the shallowest field wins, then
// a tagged one; any other tie drops the name.
func structFields(t reflect.Type) []field {
	var all []field
	collect(t, 0, map[reflect.Type]bool{}, &all)
	byName := map[string][]field{}
	var names []string
	for _, f := range all {
		if _, ok := byName[f.name]; !ok {
			names = append(names, f.name)
		}
		byName[f.name] = append(byName[f.name], f)
	}
	var out []field
	for _, n := range names {
		if f, ok := dominant(byName[n]); ok {
			out = append(out, f)
		}
	}
	return out
}

func dominant(fs []field) (field, bool) {
	min := fs[0].depth
	for _, f := range fs {
		if f.depth < min {
			min = f.depth
		}
	}
	var top []field
	for _, f := range fs {
		if f.depth == min {
			top = append(top, f)
		}
	}
	if len(top) == 1 {
		return top[0], true
	}
	var tagged []field
	for _, f := range top {
		if f.tagged {
			tagged = append(tagged, f)
		}
	}
	if len(tagged) == 1 {
		return tagged[0], true
	}
	return field{}, false
}

func collect(t reflect.Type, depth int, visiting map[reflect.Type]bool, out *[]field) {
	if visiting[t] {
		return
	}
	visiting[t] = true
	defer delete(visiting, t)
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		tag := sf.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		ft := sf.Type
		if sf.Anonymous {
			et := ft
			if et.Kind() == reflect.Pointer {
				et = et.Elem()
			}
			if !sf.IsExported() && et.Kind() != reflect.Struct {
				continue
			}
			if name == "" && et.Kind() == reflect.Struct {
				collect(et, depth+1, visiting, out)
				continue
			}
		} else if !sf.IsExported() {
			continue
		}
		f := field{name: name, typ: ft, tagged: name != "", depth: depth}
		if f.name == "" {
			f.name = sf.Name
		}
		for _, o := range strings.Split(opts, ",") {
			switch o {
			case "omitempty":
				f.omitempty = true
			case "string":
				f.quoted = true
			}
		}
		*out = append(*out, f)
	}
}
