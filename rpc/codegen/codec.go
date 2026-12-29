package codegen

import (
	"errors"
	"go/types"
)

// A native binary method carries the original request and result. All
// other methods use JSON envelopes with argN/result/error fields.
func (c contract) selectCodec(m *method, sig *types.Signature, choice string) error {
	p, r := sig.Params(), sig.Results()
	pair := p.Len() == 2 && r.Len() == 2
	if pair && choice != "json" && choice != "raw" {
		_, in := protoElement(p.At(1).Type())
		result, out := protoElement(r.At(0).Type())
		if in && out {
			m.Codec = "Protobuf"
			m.ProtoResult = types.TypeString(result, c.Imports.qualifier)
			return nil
		}
	}
	if choice == "protobuf" || usesProto(p, 1, p.Len()) || usesProto(r, 0, r.Len()-1) {
		return errors.New("protobuf requires (context.Context, *Request) (*Response, error) with concrete protobuf messages")
	}
	raw := types.NewSlice(types.Typ[types.Byte])
	if pair && choice != "json" && types.Identical(p.At(1).Type(), raw) && types.Identical(r.At(0).Type(), raw) {
		m.Codec = "Raw"
	} else if choice == "raw" {
		return errors.New("raw requires (context.Context, []byte) ([]byte, error)")
	}
	return nil
}

func usesProto(tuple *types.Tuple, start, end int) bool {
	for i := start; i < end; i++ {
		t := tuple.At(i).Type()
		if isProto(t) || isProto(types.NewPointer(t)) {
			return true
		}
	}
	return false
}

func protoElement(t types.Type) (types.Type, bool) {
	ptr, ok := types.Unalias(t).(*types.Pointer)
	if !ok {
		return nil, false
	}
	_, ok = ptr.Elem().Underlying().(*types.Struct)
	return ptr.Elem(), ok && isProto(t)
}

// Match the actual protoreflect.Message result, including when a message
// is declared in the package being generated and has no export data yet.
func isProto(t types.Type) bool {
	obj, _, _ := types.LookupFieldOrMethod(t, false, nil, "ProtoReflect")
	f, ok := obj.(*types.Func)
	if !ok {
		return false
	}
	sig := f.Signature()
	if sig.Params().Len() != 0 || sig.Results().Len() != 1 {
		return false
	}
	result, ok := types.Unalias(sig.Results().At(0).Type()).(*types.Named)
	return ok && result.Obj().Pkg() != nil && result.Obj().Pkg().Path() == "google.golang.org/protobuf/reflect/protoreflect" && result.Obj().Name() == "Message"
}
