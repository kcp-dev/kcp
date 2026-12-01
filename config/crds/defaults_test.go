/*
Copyright 2025 The kcp Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package crds

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubescheme "k8s.io/client-go/kubernetes/scheme"

	kcpscheme "github.com/kcp-dev/sdk/client/clientset/versioned/scheme"
)

// TestSchemaDefaultsSurviveTypedRoundTrip checks, for every CRD and every
// served version, that no schema default sits on a Go field that would drop
// that value when serialized.
//
// A field tagged omitempty is left out by the unstructured converter when it
// holds its zero value. If the CRD schema defaults the same field to that
// zero value (an empty string, false, 0, an empty list or map), the server
// adds the key back on every read, but a typed round trip removes it again.
// The two forms of the same object then differ, which bumps
// metadata.generation on every update, breaks list-map key correlation in
// CEL rules, and makes server-side apply see spurious changes. Pointer and
// struct fields are safe: nil has no JSON form and structs are never omitted.
//
// Fix a finding by dropping omitempty from the field or the default from the
// marker, never by keeping both.
// knownDefaultDrops are fields that fail this check today. Tracked in
// https://github.com/kcp-dev/kcp/issues/4588, remove an entry once its
// omitempty is gone. Keyed by <package>.<Struct>.<Field> of the declaring struct.
var knownDefaultDrops = map[string]bool{
	"v1alpha1.GroupResource.Group":                  true,
	"v1alpha2.GroupResource.Group":                  true,
	"v1alpha2.PermissionClaim.IdentityHash":         true,
	"v1alpha1.LogicalClusterSpec.DirectlyDeletable": true,
}

func TestSchemaDefaultsSurviveTypedRoundTrip(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, kcpscheme.AddToScheme(scheme))
	require.NoError(t, kubescheme.AddToScheme(scheme))

	entries, err := raw.ReadDir(".")
	require.NoError(t, err)

	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".yaml") {
			continue
		}
		group, resource, ok := strings.Cut(strings.TrimSuffix(name, ".yaml"), "_")
		require.Truef(t, ok, "CRD file %q is not named <group>_<resource>.yaml", name)

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			crd, err := CRD(raw, metav1.GroupResource{Group: group, Resource: resource})
			require.NoError(t, err)

			var findings []string
			for _, version := range crd.Spec.Versions {
				if version.Schema == nil || version.Schema.OpenAPIV3Schema == nil {
					continue
				}
				gvk := schema.GroupVersionKind{Group: crd.Spec.Group, Version: version.Name, Kind: crd.Spec.Names.Kind}
				obj, err := scheme.New(gvk)
				if runtime.IsNotRegisteredError(err) {
					// no Go type, so nothing can round trip through one.
					t.Logf("skipping %s: no Go type registered", gvk)
					continue
				}
				require.NoError(t, err)

				walkSchema(version.Schema.OpenAPIV3Schema, reflect.TypeOf(obj).Elem(), gvk.String(), &findings)
			}
			require.Emptyf(t, findings, "schema defaults that a typed round trip drops:\n  %s", strings.Join(findings, "\n  "))
		})
	}
}

// walkSchema descends the schema and the Go type in parallel and records every
// property whose default is the zero value of an omitempty field.
func walkSchema(s *apiextensionsv1.JSONSchemaProps, typ reflect.Type, path string, findings *[]string) {
	typ = deref(typ)

	switch {
	case len(s.Properties) > 0 && typ.Kind() == reflect.Struct:
		fields := fieldsByJSONName(typ)
		for name, prop := range s.Properties {
			f, ok := fields[name]
			if !ok {
				continue
			}
			propPath := path + "." + name
			if prop.Default != nil && !knownDefaultDrops[f.owner.String()+"."+f.field.Name] {
				if finding := checkDefault(&prop, f.field, propPath); finding != "" {
					*findings = append(*findings, finding)
				}
			}
			walkSchema(&prop, f.field.Type, propPath, findings)
		}

	case s.Items != nil && s.Items.Schema != nil && (typ.Kind() == reflect.Slice || typ.Kind() == reflect.Array):
		walkSchema(s.Items.Schema, typ.Elem(), path+"[]", findings)

	case s.AdditionalProperties != nil && s.AdditionalProperties.Schema != nil && typ.Kind() == reflect.Map:
		walkSchema(s.AdditionalProperties.Schema, typ.Elem(), path+"[*]", findings)
	}
}

// checkDefault returns a description of the problem when the property's
// default is the zero value of the omitempty field, or "" when it is fine.
func checkDefault(prop *apiextensionsv1.JSONSchemaProps, field reflect.StructField, path string) string {
	_, omitempty := parseJSONTag(field)
	if !omitempty {
		return ""
	}

	var value any
	if err := json.Unmarshal(prop.Default.Raw, &value); err != nil {
		return fmt.Sprintf("%s: cannot decode default %s: %v", path, prop.Default.Raw, err)
	}

	// Mirror isEmpty in k8s.io/apimachinery/pkg/runtime/converter.go: these
	// are the values the unstructured converter leaves out.
	var zero bool
	switch field.Type.Kind() {
	case reflect.String:
		v, ok := value.(string)
		zero = ok && v == ""
	case reflect.Bool:
		v, ok := value.(bool)
		zero = ok && !v
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		v, ok := value.(float64)
		zero = ok && v == 0
	case reflect.Slice, reflect.Array:
		v, ok := value.([]any)
		zero = ok && len(v) == 0
	case reflect.Map:
		v, ok := value.(map[string]any)
		zero = ok && len(v) == 0
	default:
		// Pointers are omitted only when nil, which no default produces.
		// Structs are never omitted.
		return ""
	}
	if !zero {
		return ""
	}

	return fmt.Sprintf("%s: default %s is the zero value of omitempty field %s.%s %s",
		path, prop.Default.Raw, field.Type.String(), field.Name, field.Type.Kind())
}

// ownedField is a struct field together with the struct that declares it,
// which differs from the walked struct for inlined embedded fields.
type ownedField struct {
	field reflect.StructField
	owner reflect.Type
}

// fieldsByJSONName maps the JSON property names of a struct to its fields,
// flattening inlined embedded structs.
func fieldsByJSONName(typ reflect.Type) map[string]ownedField {
	fields := map[string]ownedField{}
	for field := range typ.Fields() {
		name, _ := parseJSONTag(field)
		if name == "-" {
			continue
		}
		if name == "" && field.Anonymous {
			if embedded := deref(field.Type); embedded.Kind() == reflect.Struct {
				maps.Copy(fields, fieldsByJSONName(embedded))
			}
			continue
		}
		if name == "" {
			name = field.Name
		}
		fields[name] = ownedField{field: field, owner: typ}
	}
	return fields
}

func parseJSONTag(field reflect.StructField) (name string, omitempty bool) {
	tag := field.Tag.Get("json")
	name, opts, _ := strings.Cut(tag, ",")
	for opt := range strings.SplitSeq(opts, ",") {
		if opt == "omitempty" {
			omitempty = true
		}
	}
	return name, omitempty
}

func deref(typ reflect.Type) reflect.Type {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	return typ
}
