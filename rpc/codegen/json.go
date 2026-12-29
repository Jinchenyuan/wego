package codegen

import (
	"go/types"
	"reflect"
	"regexp"
)

type jsonFrame struct {
	Name, Field, Prefix, Type string
}

type jsonField struct {
	Name, Prefix, Kind, Element string
	ElementShape                string
	Children                    []jsonField
}

var simpleJSONKey = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)

// Specialize only closed, local records with repeated scalar rows. In
// particular, do not bypass user methods, embedded fields or tag options.
func (c *contract) addJSONFrame(name, field, prefix string, t types.Type) {
	root, ok := t.(*types.Named)
	if !ok {
		return
	}
	fields := c.jsonFields(root, true)
	hasRows := false
	for _, f := range fields {
		if f.Children != nil {
			hasRows = true
			c.JSONShapes[f.Element] = f.ElementShape
		}
	}
	if !hasRows {
		return
	}
	key := root.Obj().Name()
	c.JSONRecords[key] = fields
	c.JSONShapes[key] = types.TypeString(t.Underlying(), c.Imports.qualifier)
	c.JSONFrames = append(c.JSONFrames, jsonFrame{
		Name: c.Prefix + name, Field: field, Prefix: prefix, Type: key,
	})
}

func (c *contract) jsonFields(n *types.Named, allowSlice bool) []jsonField {
	if !n.Obj().Exported() || n.Obj().Pkg() == nil || n.Obj().Pkg().Path() != "wego.local/contract" ||
		n.NumMethods() != 0 || n.TypeParams().Len() != 0 {
		return nil
	}
	s, ok := n.Underlying().(*types.Struct)
	if !ok || s.NumFields() == 0 {
		return nil
	}
	seen := map[string]bool{}
	var fields []jsonField
	for i := range s.NumFields() {
		v := s.Field(i)
		key := reflect.StructTag(s.Tag(i)).Get("json")
		if key == "" {
			key = v.Name()
		}
		if v.Embedded() || !v.Exported() || !simpleJSONKey.MatchString(key) || key == "-" || seen[key] {
			return nil
		}
		seen[key] = true
		prefix := ","
		if i == 0 {
			prefix = "{"
		}
		f := jsonField{Name: v.Name(), Prefix: prefix + `"` + key + `":`}
		switch v.Type() {
		case types.Typ[types.String]:
			f.Kind = "String"
		case types.Typ[types.Int]:
			f.Kind = "Int"
		case types.Typ[types.Bool]:
			f.Kind = "Bool"
		default:
			slice, ok := v.Type().(*types.Slice)
			if !allowSlice || !ok {
				return nil
			}
			elem, ok := slice.Elem().(*types.Named)
			if !ok {
				return nil
			}
			f.Children = c.jsonFields(elem, false)
			if f.Children == nil {
				return nil
			}
			f.Element = elem.Obj().Name()
			f.ElementShape = types.TypeString(elem.Underlying(), c.Imports.qualifier)
		}
		fields = append(fields, f)
	}
	return fields
}
