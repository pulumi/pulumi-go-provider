// Copyright 2023, Pulumi Corporation.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package ende - ENcoding and DEcoding resource.Property* values
package ende

import (
	"fmt"
	"reflect"

	"github.com/pulumi/pulumi-go-provider/infer/types"
	"github.com/pulumi/pulumi-go-provider/internal/introspect"
	"github.com/pulumi/pulumi-go-provider/internal/putil"

	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	rarchive "github.com/pulumi/pulumi/sdk/v3/go/common/resource/archive"
	rasset "github.com/pulumi/pulumi/sdk/v3/go/common/resource/asset"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource/sig"
	"github.com/pulumi/pulumi/sdk/v3/go/common/util/contract"
	"github.com/pulumi/pulumi/sdk/v3/go/common/util/mapper"
	"github.com/pulumi/pulumi/sdk/v3/go/property"
)

// AssetSignature is a unique key for use for assets in the AssetOrArchive union type.
const AssetSignature = "a9e28acb8ab501f883219e7c9f624fb6"

// ArchiveSignature is a unique key for use for archives in the AssetOrArchive union type.
const ArchiveSignature = "195f3948f6769324d4661e1e245f3a4d"

// Encoder holds a look-aside table of information that can be encoded into a
// [resource.PropertyMap] but cannot be encoded into a plain Go struct.
//
// Encoder is a byproduct of [Decode], and a non-zero Encoder should be used whenever
// possible. If it is not possible to derive an Encoder, it safe to use the zero value of
// Encoder.
type Encoder struct{ *ende }

// Decode a property map to a `pulumi:"x"` annotated struct.
//
// The returned mapper can restore the metadata it removed when translating `dst` back to
// a property map. If the shape of `T` matches `m`, then this will be a no-op:
//
//	encoder, value, _ := Decode(m)
//	m, _ = encoder.Encode(value)
func Decode[T any](m property.Map) (Encoder, T, mapper.MappingError) {
	rm := resource.ToResourcePropertyValue(property.New(m)).ObjectValue()
	var dst T
	enc, err := decode(rm, &dst, false, false)
	return enc, dst, err
}

// DecodeTolerateMissing is like Decode, but doesn't return an error for a missing value.
func DecodeTolerateMissing[T any](m property.Map, dst T) (Encoder, mapper.MappingError) {
	rm := resource.ToResourcePropertyValue(property.New(m)).ObjectValue()
	return decode(rm, dst, false, true)
}

func DecodeConfig[T any](m property.Map, dst T) (Encoder, mapper.MappingError) {
	rm := resource.ToResourcePropertyValue(property.New(m)).ObjectValue()
	return decode(rm, dst, true, false)
}

func decode(
	m resource.PropertyMap, dst any, ignoreUnrecognized, allowMissing bool,
) (Encoder, mapper.MappingError) {
	e := new(ende)
	target := reflect.ValueOf(dst)
	for target.Type().Kind() == reflect.Pointer {
		if target.IsNil() {
			target.Set(reflect.New(target.Type().Elem()))
		}
		target = target.Elem()
	}
	m = e.simplify(m, target.Type())
	return Encoder{e}, mapper.New(&mapper.Opts{
		IgnoreUnrecognized: ignoreUnrecognized,
		IgnoreMissing:      allowMissing,
	}).Decode(m.Mappable(), target.Addr().Interface())
}

func DecodeAny(m property.Map, dst any) (Encoder, mapper.MappingError) {
	rm := resource.ToResourcePropertyValue(property.New(m)).ObjectValue()
	return decode(rm, dst, false, false)
}

// A Visitor is called by [Visit] for each known leaf value in a property map, with the
// static type the value will decode into. typ is nil when the value has no corresponding
// type information. secret is true if the value or any of its ancestors is secret. path
// is only valid for the duration of the call.
type Visitor func(typ reflect.Type, v resource.PropertyValue, path resource.PropertyPath, secret bool)

// Visit walks m as it would be decoded into T, calling visit on each known leaf value.
//
// Unknown values are not visited, since they don't have a value yet.
func Visit[T any](m property.Map, visit Visitor) {
	rm := resource.ToResourcePropertyValue(property.New(m)).ObjectValue()
	e := &ende{visitor: visit}
	e.simplify(rm, reflect.TypeFor[T]())
}

// An ENcoder DEcoder.
type ende struct {
	changes []change

	// visitor, if set, is called on each known leaf value found during walk.
	visitor Visitor
	// secretDepth counts the secret wrappers enclosing the value currently being
	// walked.
	secretDepth int
	// present holds the paths of optional value-typed primitive fields that were
	// explicitly present in the decoded input, so Encode can distinguish a zero the
	// user supplied (kept) from a zero the decode materialized (dropped).
	present map[string]bool
}

type change struct {
	path        resource.PropertyPath
	computed    bool // true if this output's value is known.
	secret      bool // true if this output's value is secret.
	forceOutput bool // true if this should be reserialized as an output.

	emptyAction int8
}

func (p change) apply(v resource.PropertyValue) resource.PropertyValue {
	if p.forceOutput {
		// Set v as an output preemptively.
		v = resource.NewOutputProperty(resource.Output{
			Element: v,
			Known:   true,
			Secret:  false,
		})
	}
	if p.computed {
		v = putil.MakeComputed(v)
	}
	if p.secret {
		v = putil.MakeSecret(v)
	}
	return v
}

func (e *ende) simplify(m resource.PropertyMap, dst reflect.Type) resource.PropertyMap {
	return e.walk(
		resource.NewObjectProperty(m),
		resource.PropertyPath{},
		dst,
		false, /* align types */
	).ObjectValue()
}

func propertyPathEqual(s1, s2 resource.PropertyPath) bool {
	if len(s1) != len(s2) {
		return false
	}
	for i, v1 := range s1 {
		if v1 != s2[i] {
			return false
		}
	}
	return true
}

func (e *ende) mark(c change) {
	if len(e.changes) > 0 && propertyPathEqual(e.changes[len(e.changes)-1].path, c.path) {
		o := e.changes[len(e.changes)-1]
		c.computed = c.computed || o.computed
		c.secret = c.secret || o.secret
		if c.emptyAction == isNil {
			c.emptyAction = o.emptyAction
		}

		e.changes = e.changes[:len(e.changes)-1]
	}
	e.changes = append(e.changes, c)
}

func (e *ende) walk(
	v resource.PropertyValue, path resource.PropertyPath, typ reflect.Type,
	alignTypes bool,
) resource.PropertyValue {
	if typ == nil {
		// We can't align types when we don't have type info
		alignTypes = false
	} else {
		for typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
	}

	switch {
	case v.IsSecret():
		// To allow full fidelity reconstructing maps, we extract nested secrets
		// first. We then extract the top level secret. We need this ordering to
		// re-embed nested secrets.
		e.secretDepth++
		el := e.walk(v.SecretValue().Element, path, typ, alignTypes)
		e.secretDepth--
		e.mark(change{path: path, secret: true})
		return el
	case v.IsComputed():
		el := e.walk(v.Input().Element, path, typ, true)
		e.mark(change{path: path, computed: true})
		return el
	case v.IsOutput():
		output := v.OutputValue()
		if output.Secret {
			e.secretDepth++
		}
		el := e.walk(output.Element, path, typ, !output.Known)
		if output.Secret {
			e.secretDepth--
		}
		e.mark(change{
			path:        path,
			computed:    !output.Known,
			secret:      output.Secret,
			forceOutput: true,
		})

		return el
	}

	var elemType reflect.Type
	if typ != nil {
		switch typ.Kind() {
		case reflect.Slice, reflect.Array, reflect.Map:
			elemType = typ.Elem()
		}
	}

	if !alignTypes {
		switch {
		case v.IsArray():
			return e.walkArray(v, path, elemType, alignTypes)
		case v.IsObject():
			// We need to walk structs in a strongly typed way, so we omit
			// them here.
			if typ == nil || typ.Kind() != reflect.Struct {
				return e.walkMap(v, path, elemType, alignTypes)
			}
		case typ == reflect.TypeFor[types.AssetOrArchive]():
			// Translate Pulumi's AssetOrArchive union type to types.AssetOrArchive.
			// See #237 for more background.
			//
			// Wrap the typed asset/archive PropertyValue under the appropriate signature key
			// so the mapper sees the field tags it expects, but keep the original typed
			// pointer rather than reflecting it into a map. The engine's RPC unmarshal already
			// recursively types inner Assets entries on a *archive.Archive; reflecting through
			// resource.NewPropertyValue would flatten those into raw map[string]any values that
			// the generic mapper.Decode can no longer recover into typed *asset.Asset /
			// *archive.Archive pointers.
			obj := resource.PropertyMap{}
			if v.IsAsset() {
				obj[AssetSignature] = v
			} else if v.IsArchive() {
				obj[ArchiveSignature] = v
			}
			return resource.NewObjectProperty(obj)
		// This is a scalar value, so we can return it as is.
		default:
			if e.visitor != nil {
				e.visitor(typ, v, path, e.secretDepth > 0)
			}
			return v
		}
	}

	contract.Assertf(!putil.IsComputed(v), "failed to strip computed")
	contract.Assertf(!putil.IsSecret(v), "failed to strip secrets")
	contract.Assertf(!v.IsOutput(), "failed to strip outputs")

	switch typ.Kind() {
	case reflect.Array, reflect.Slice:
		return e.walkArray(v, path, elemType, alignTypes)
	case reflect.Map:
		return e.walkMap(v, path, elemType, alignTypes)
	case reflect.Struct:
		if alignTypes && typ == reflect.TypeFor[resource.Archive]() {
			// The mapper requires the archive signature even for an unknown value.
			// Its JSON tag is invisible to the Pulumi field walk below.
			return resource.NewObjectProperty(resource.PropertyMap{
				sig.Key: resource.NewStringProperty(sig.ArchiveSig),
			})
		}
		result := resource.PropertyMap{}
		if v.IsObject() {
			result = v.ObjectValue().Copy()
		}
		for _, field := range reflect.VisibleFields(typ) {
			tag, err := introspect.ParseTag(field)
			if err != nil || tag.Internal {
				continue
			}
			pName := resource.PropertyKey(tag.Name)
			path := append(path, tag.Name)
			if vInner, ok := result[pName]; ok {
				if tag.Optional && isValuePrimitive(field.Type) && !isNullish(vInner) {
					e.markPresent(path)
				}
				result[pName] = e.walk(vInner, path, field.Type, alignTypes)
			} else {
				if tag.Optional || !alignTypes {
					continue
				}
				// Create a new unknown output, which we will then type
				result[pName] = e.walk(resource.NewNullProperty(),
					path, field.Type, true)
			}
		}
		return resource.NewObjectProperty(result)
	case reflect.String:
		if v.IsString() {
			return v
		}
		return resource.NewStringProperty("")
	case reflect.Bool:
		if v.IsBool() {
			return v
		}
		return resource.NewBoolProperty(false)
	case reflect.Int, reflect.Int64, reflect.Float32, reflect.Float64:
		if v.IsNumber() {
			return v
		}
		return resource.NewNumberProperty(0)
	default:
		return v
	}
}

func (e *ende) walkArray(
	v resource.PropertyValue, path resource.PropertyPath,
	elemType reflect.Type, alignTypes bool,
) resource.PropertyValue {
	results := []resource.PropertyValue{}
	if v.IsArray() {
		arr := v.ArrayValue()
		if len(arr) == 0 {
			var action int8
			if arr != nil {
				action = isEmptyArr
			}
			e.mark(change{path: path, emptyAction: action})
		}
		results = make([]resource.PropertyValue, len(arr))
		for i, v := range arr {
			path := append(path, i)
			results[i] = e.walk(v, path, elemType, alignTypes)
		}
	}
	return resource.NewArrayProperty(results)
}

func (e *ende) walkMap(
	v resource.PropertyValue, path resource.PropertyPath,
	elemType reflect.Type, alignTypes bool,
) resource.PropertyValue {
	result := resource.PropertyMap{}
	if v.IsObject() {
		obj := v.ObjectValue()
		result = make(resource.PropertyMap, len(obj))
		if len(obj) == 0 {
			var action int8
			if obj != nil {
				action = isEmptyMap
			}
			e.mark(change{path: path, emptyAction: action})
		}
		for k, v := range obj {
			path := append(path, string(k))
			result[k] = e.walk(v, path, elemType, alignTypes)
		}
	}
	return resource.NewObjectProperty(result)
}

func (e *ende) Encode(src any) (resource.PropertyMap, mapper.MappingError) {
	props, err := mapper.New(&mapper.Opts{
		IgnoreMissing: true,
	}).Encode(src)
	if err != nil {
		return nil, err
	}

	m := resource.NewPropertyValueRepl(props,
		nil, // keys are not changed
		flattenAssets)

	contract.Assertf(!m.ContainsUnknowns(),
		"NewPropertyMapFromMap cannot produce unknown values")
	contract.Assertf(!m.ContainsSecrets(),
		"NewPropertyMapFromMap cannot produce secrets")
	if e != nil {
		for _, s := range e.changes {
			v, ok := s.path.Get(m)
			if !ok && s.emptyAction == isNil {
				continue
			}

			if s.emptyAction != isNil && v.IsNull() {
				switch s.emptyAction {
				case isEmptyMap:
					v = resource.NewObjectProperty(resource.PropertyMap{})
				case isEmptyArr:
					v = resource.NewArrayProperty([]resource.PropertyValue{})
				default:
					panic(s.emptyAction)
				}
			}

			s.path.Set(m, s.apply(v))
		}
	}

	// A non-pointer optional field cannot distinguish "unset" from the zero
	// value, so a zero value the encoder materialized is omitted. A zero the
	// input explicitly carried (recorded in e.present) is kept.
	var keep func(resource.PropertyPath) bool
	if e != nil && len(e.present) > 0 {
		keep = func(p resource.PropertyPath) bool { return e.present[p.String()] }
	}
	dropZeroOptionals(m, reflect.TypeOf(src), nil, keep)

	return m.ObjectValue(), nil
}

// DropZeroOptionalPrimitives removes optional value-typed primitive fields that hold
// their type's zero value, unconditionally. Use this to normalize both sides of a diff:
// zeros and absence are indistinguishable in diff exactly when the type can't
// distinguish them in Go.
func DropZeroOptionalPrimitives(v resource.PropertyValue, typ reflect.Type) {
	dropZeroOptionals(v, typ, nil, nil)
}

// dropZeroOptionals removes optional value-typed primitive fields that hold their
// type's zero value, except fields whose path keep reports as explicitly present.
func dropZeroOptionals(
	v resource.PropertyValue, typ reflect.Type,
	path resource.PropertyPath, keep func(resource.PropertyPath) bool,
) {
	if typ == nil {
		return
	}
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	switch typ.Kind() {
	case reflect.Struct:
		if !v.IsObject() {
			return
		}
		obj := v.ObjectValue()
		for _, field := range reflect.VisibleFields(typ) {
			tag, err := introspect.ParseTag(field)
			if err != nil || tag.Internal {
				continue
			}
			key := resource.PropertyKey(tag.Name)
			fv, ok := obj[key]
			if !ok {
				continue
			}
			fieldPath := append(path, tag.Name)
			if tag.Optional && isZeroPrimitive(fv, field.Type) &&
				(keep == nil || !keep(fieldPath)) {
				delete(obj, key)
				continue
			}
			dropZeroOptionals(fv, field.Type, fieldPath, keep)
		}
	case reflect.Slice, reflect.Array:
		if !v.IsArray() {
			return
		}
		for i, el := range v.ArrayValue() {
			dropZeroOptionals(el, typ.Elem(), append(path, i), keep)
		}
	case reflect.Map:
		if !v.IsObject() {
			return
		}
		for k, el := range v.ObjectValue() {
			dropZeroOptionals(el, typ.Elem(), append(path, string(k)), keep)
		}
	}
}

// isValuePrimitive reports whether typ is a non-pointer primitive kind: the kinds whose
// optional fields cannot distinguish "unset" from their zero value.
func isValuePrimitive(typ reflect.Type) bool {
	switch typ.Kind() {
	case reflect.String, reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return true
	}
	return false
}

// isNullish reports whether v is null under any secret or output wrappers. A null input
// is "unset", not an explicitly supplied value.
func isNullish(v resource.PropertyValue) bool {
	for {
		switch {
		case v.IsSecret():
			v = v.SecretValue().Element
		case v.IsOutput():
			v = v.OutputValue().Element
		default:
			return v.IsNull()
		}
	}
}

func (e *ende) markPresent(path resource.PropertyPath) {
	if e.present == nil {
		e.present = map[string]bool{}
	}
	e.present[path.String()] = true
}

// isZeroPrimitive reports whether v holds the zero value for the primitive (non-pointer)
// type typ. Unknown values are never zero: they may resolve to anything. A pointer field
// distinguishes unset (nil) from zero on its own, so pointer kinds always report false.
func isZeroPrimitive(v resource.PropertyValue, typ reflect.Type) bool {
	for v.IsSecret() || v.IsOutput() {
		if v.IsSecret() {
			v = v.SecretValue().Element
		} else {
			output := v.OutputValue()
			if !output.Known {
				return false
			}
			v = output.Element
		}
	}
	if v.IsComputed() {
		return false
	}
	switch typ.Kind() {
	case reflect.String:
		return v.IsString() && v.StringValue() == ""
	case reflect.Bool:
		return v.IsBool() && !v.BoolValue()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return v.IsNumber() && v.NumberValue() == 0
	}
	return false
}

const (
	isNil      = iota
	isEmptyMap = iota
	isEmptyArr = iota
)

// flattenAssets pulls out assets and archives from AssetOrArchive objects.
// See #237 for more background.
// From:
//
//	types.AssetSignature:
//		sig.Key: sig.AssetSig
//			...
//
// To:
//
//	sig.Key: sig.AssetSig
//		...
func flattenAssets(a any) (resource.PropertyValue, bool) {
	aMap, ok := a.(map[string]any)
	if !ok {
		return resource.NewNullProperty(), false
	}

	rawAsset, hasAsset := aMap[AssetSignature]
	rawArchive, hasArchive := aMap[ArchiveSignature]

	if hasAsset && hasArchive {
		panic(`Encountered both an asset and an archive in the same AssetOrArchive. This
should never happen. Please file an issue at https://github.com/pulumi/pulumi-go-provider/issues.`)
	}

	// After `raw` is set, it doesn't matter if we have an asset or an archive.
	raw := rawAsset
	if hasArchive {
		raw = rawArchive
	}

	if asset, ok := raw.(map[string]any); ok {
		if kind, ok := asset[sig.Key]; ok {
			switch kind {
			case sig.AssetSig:
				a, isAsset, err := rasset.Deserialize(asset)
				if err != nil {
					panic(fmt.Sprintf("failed to deserialize asset in AssetOrArchive: %v", err))
				}
				if !isAsset {
					panic(`Encountered an AssetOrArchive value that did not deserialize as an asset. This should
never happen. Please file an issue at https://github.com/pulumi/pulumi-go-provider/issues.`)
				}
				return resource.NewProperty(a), true
			case sig.ArchiveSig:
				a, isArchive, err := rarchive.Deserialize(asset)
				if err != nil {
					panic(fmt.Sprintf("failed to deserialize archive in AssetOrArchive: %v", err))
				}
				if !isArchive {
					panic(`Encountered an AssetOrArchive value that did not deserialize as an archive. This should
never happen. Please file an issue at https://github.com/pulumi/pulumi-go-provider/issues.`)
				}
				return resource.NewProperty(a), true
			default:
				panic(`Encountered an unknown kind in an AssetOrArchive. This should never
happen. Please file an issue at https://github.com/pulumi/pulumi-go-provider/issues.`)
			}
		}
	}

	return resource.NewNullProperty(), false
}

// Mark an encoder as generating values only.
//
// This is appropriate when you are encoding a value where all fields must be known, such
// as a non-preview create or update.
func (e *ende) AllowUnknown(allowUnknowns bool) Encoder {
	if allowUnknowns {
		return Encoder{e}
	}

	// If we don't allow unknowns, strip all fields that can accept them.

	changes := make([]change, 0, len(e.changes))

	for _, v := range e.changes {
		v.computed = false
		changes = append(changes, v)
	}

	return Encoder{&ende{changes: changes, present: e.present}}
}
