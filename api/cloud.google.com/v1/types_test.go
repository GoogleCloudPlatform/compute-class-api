/*
* Copyright 2025 Google LLC
*
* Licensed under the Apache License, Version 2.0 (the "License");
* you may not use this file except in compliance with the License.
* You may obtain a copy of the License at
*
*     https://www.apache.org/licenses/LICENSE-2.0
*
*     Unless required by applicable law or agreed to in writing, software
*     distributed under the License is distributed on an "AS IS" BASIS,
*     WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
*     See the License for the specific language governing permissions and
*     limitations under the License.
 */

// Package v1 contains unit tests for ComputeClass API validation and serialization.
//
// types_test.go implements Layer 1 (Unit Test) validation for ComputeClass API.
//
// Scope & Design:
//   - Directly validates custom CEL rules (+kubebuilder:validation:XValidation:rule) defined in types.go
//     using AST parsing and the cel-go evaluation engine for rapid, isolated testing without an API server.
//   - Validates Protobuf tag ordering and serialization integrity across all structs.
//   - Standard OpenAPI schema annotations (e.g., +kubebuilder:validation:Enum, Minimum, Pattern, MaxItems)
//     are validated by controller-gen / CRD generation and should not be tested with synthetic Go struct tests here.
//   - When adding new custom CEL rules, add focused boundary test cases (valid, invalid, omitted/nil) here,
//     NOT in integration_test.go (which is strictly for minimal envtest smoke checks and CRD CEL budget validation).
//   - If a new CEL rule uses constructs not yet wired in the Layer 1 harness (e.g., oldSelf transition rules,
//     cel.OptionalTypes(), or markers on new AST nodes), extend createCELProgram / getTypeValidationRules here
//     rather than moving unit test cases into integration_test.go.
package v1

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/ext"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Embedding the file is needed because the test is also executed inside google3 (this repo is copied by copybara)
// where it's not executed from the package root directory.
//
//go:embed types.go
var typesGoSource []byte

func parseFile(t *testing.T, filename string, src any) *ast.File {
	t.Helper()
	fset := token.NewFileSet()
	node, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil {
		t.Fatalf("Failed to parse %s: %v", filename, err)
	}
	return node
}

func findStructTypeSpec(t *testing.T, file *ast.File, structName string) (*ast.GenDecl, *ast.TypeSpec, *ast.StructType) {
	t.Helper()
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			typeSpec, ok := spec.(*ast.TypeSpec)
			if !ok || typeSpec.Name.Name != structName {
				continue
			}
			structType, _ := typeSpec.Type.(*ast.StructType)
			return gd, typeSpec, structType
		}
	}
	t.Fatalf("Could not find struct %s in types.go", structName)
	return nil, nil, nil
}

func findFieldByJSONTag(structType *ast.StructType, jsonFieldName string) *ast.Field {
	if structType == nil {
		return nil
	}
	for _, field := range structType.Fields.List {
		if field.Tag == nil {
			continue
		}
		tagString, err := strconv.Unquote(field.Tag.Value)
		if err != nil {
			continue
		}
		tag := reflect.StructTag(tagString)
		jsonTag := strings.Split(tag.Get("json"), ",")[0]
		if jsonTag == jsonFieldName {
			return field
		}
	}
	return nil
}

func collectCommentGroups(gd *ast.GenDecl, typeSpec *ast.TypeSpec, structType *ast.StructType) []*ast.CommentGroup {
	var comments []*ast.CommentGroup
	if typeSpec != nil && typeSpec.Doc != nil {
		comments = append(comments, typeSpec.Doc)
	}
	if gd != nil && gd.Doc != nil {
		comments = append(comments, gd.Doc)
	}
	if structType != nil {
		for _, field := range structType.Fields.List {
			if field.Doc != nil {
				comments = append(comments, field.Doc)
			}
		}
	}
	return comments
}

// markerCommentGroup returns the comment group closest above the doc comment of
// gd, or nil if there is none. Type-level markers can be kept in such a
// separate block (for example the +genclient and +kubebuilder block above
// ComputeClass). controller-gen attaches this group to the type and treats
// groups further up as package-level, but Go does not attach it to the type
// because a blank line separates it from the doc comment.
func markerCommentGroup(file *ast.File, gd *ast.GenDecl) *ast.CommentGroup {
	start := gd.Pos()
	if gd.Doc != nil {
		start = gd.Doc.Pos()
	}
	var prevEnd token.Pos
	for _, decl := range file.Decls {
		if end := decl.End(); end < start && end > prevEnd {
			prevEnd = end
		}
	}
	// file.Comments is in source order, so the last match is the closest group.
	var closest *ast.CommentGroup
	for _, cg := range file.Comments {
		if cg.Pos() > prevEnd && cg.End() < start {
			closest = cg
		}
	}
	return closest
}

func getTypeValidationRules(t *testing.T, structName, ruleSubString string) []string {
	t.Helper()
	node := parseFile(t, "types.go", typesGoSource)
	gd, typeSpec, structType := findStructTypeSpec(t, node, structName)

	var rules []string
	commentGroups := collectCommentGroups(gd, typeSpec, structType)
	if group := markerCommentGroup(node, gd); group != nil {
		commentGroups = append(commentGroups, group)
	}
	for _, cg := range commentGroups {
		for _, comment := range cg.List {
			if rule := extractRuleFromComment(t, comment.Text, ruleSubString); rule != nil {
				rules = append(rules, *rule)
			}
		}
	}
	if len(rules) == 0 {
		t.Fatalf("Could not find validation rules with %q at struct %s in types.go", ruleSubString, structName)
	}
	return rules
}

func extractRuleFromComment(t *testing.T, commentText string, ruleSubString string) *string {
	if !strings.Contains(commentText, "+kubebuilder:validation:XValidation:rule") || (ruleSubString != "" && !strings.Contains(commentText, ruleSubString)) {
		return nil
	}
	idx := strings.Index(commentText, "rule=")
	if idx == -1 {
		return nil
	}
	rest := commentText[idx+len("rule="):]
	quotedRule, err := strconv.QuotedPrefix(rest)
	if err != nil {
		t.Logf("Failed to parse quoted rule from comment: %v", err)
		return nil
	}
	var rule string
	rule, err = strconv.Unquote(quotedRule)
	if err != nil {
		t.Logf("Failed to unquote rule: %v", err)
		return nil
	}
	return &rule
}

func getFieldValidationRules(t *testing.T, structName string, jsonFieldName string) []string {
	t.Helper()
	node := parseFile(t, "types.go", typesGoSource)
	_, _, structType := findStructTypeSpec(t, node, structName)
	field := findFieldByJSONTag(structType, jsonFieldName)
	if field == nil || field.Doc == nil {
		t.Fatalf("Could not find field %q in struct %s", jsonFieldName, structName)
		return nil
	}

	var rules []string
	for _, comment := range field.Doc.List {
		if rule := extractRuleFromComment(t, comment.Text, ""); rule != nil {
			rules = append(rules, *rule)
		}
	}
	if len(rules) == 0 {
		t.Fatalf("Could not find validation rules for field %q in struct %s in types.go", jsonFieldName, structName)
	}
	return rules
}

func getFieldEnumValidationRule(t *testing.T, structName string, jsonFieldName string) string {
	t.Helper()
	node := parseFile(t, "types.go", typesGoSource)
	_, _, structType := findStructTypeSpec(t, node, structName)
	field := findFieldByJSONTag(structType, jsonFieldName)
	if field == nil || field.Doc == nil {
		t.Fatalf("Could not find field %q in struct %s", jsonFieldName, structName)
		return ""
	}

	for _, comment := range field.Doc.List {
		if strings.Contains(comment.Text, "+kubebuilder:validation:Enum=") {
			return parseEnumCommentToCEL(jsonFieldName, comment.Text)
		}
	}
	t.Fatalf("Could not find Enum validation rule for field %q in struct %s", jsonFieldName, structName)
	return ""
}

// parseEnumCommentToCEL converts a +kubebuilder:validation:Enum marker into a synthetic
// CEL expression. In Kubernetes OpenAPI validation, enums are validated via schema validation
// rather than CEL, but synthesizing a CEL expression here allows unit tests to reuse the
// existing CEL evaluation test harness.
func parseEnumCommentToCEL(jsonFieldName, commentText string) string {
	idx := strings.Index(commentText, "+kubebuilder:validation:Enum=")
	enumStr := strings.TrimSpace(commentText[idx+len("+kubebuilder:validation:Enum="):])
	enumStr = strings.TrimPrefix(enumStr, "{")
	enumStr = strings.TrimSuffix(enumStr, "}")
	values := strings.Split(enumStr, ";")
	var quotedValues []string
	for _, v := range values {
		quotedValues = append(quotedValues, fmt.Sprintf("'%s'", strings.TrimSpace(v)))
	}
	return fmt.Sprintf("!has(self.%s) || self.%s in [%s]", jsonFieldName, jsonFieldName, strings.Join(quotedValues, ", "))
}

// createCELProgram compiles a validation rule. oldSelf is declared as an
// optional value, as Kubernetes does for rules with optionalOldSelf=true: pass
// types.OptionalNone when the object is created and types.OptionalOf(<stored
// object>) when it is updated. Kubernetes gives rules that use oldSelf without
// optionalOldSelf a plain oldSelf value, so this helper does not model them.
func createCELProgram(t *testing.T, rule string) cel.Program {
	t.Helper()
	env, err := cel.NewEnv(
		cel.Variable("self", cel.DynType),
		cel.Variable("oldSelf", cel.OptionalType(cel.DynType)),
		cel.OptionalTypes(),
		ext.Strings(),
	)
	if err != nil {
		t.Fatalf("Failed to create CEL environment: %v", err)
	}

	ast, issues := env.Compile(rule)
	if issues != nil && issues.Err() != nil {
		t.Fatalf("Failed to compile CEL rule: %v", issues.Err())
	}

	program, err := env.Program(ast)
	if err != nil {
		t.Fatalf("Failed to create CEL program: %v", err)
	}

	return program
}

func ptr[T any](v T) *T {
	return &v
}

func mustConvertToMap(t *testing.T, obj interface{}) map[string]interface{} {
	t.Helper()
	data, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("Failed to marshal object to JSON: %v", err)
	}
	var res map[string]interface{}
	err = json.Unmarshal(data, &res)
	if err != nil {
		t.Fatalf("Failed to unmarshal JSON to map: %v", err)
	}
	return escapeMapKeys(res)
}

func escapeMapKeys(m map[string]interface{}) map[string]interface{} {
	res := make(map[string]interface{})
	for k, v := range m {
		if v == nil {
			continue
		}
		newK := strings.ReplaceAll(k, ".", "__dot__")
		if nestedMap, ok := v.(map[string]interface{}); ok {
			res[newK] = escapeMapKeys(nestedMap)
		} else if slice, ok := v.([]interface{}); ok {
			res[newK] = escapeSliceElements(slice)
		} else {
			res[newK] = v
		}
	}
	return res
}

func escapeSliceElements(s []interface{}) []interface{} {
	res := make([]interface{}, len(s))
	for i, v := range s {
		if nestedMap, ok := v.(map[string]interface{}); ok {
			res[i] = escapeMapKeys(nestedMap)
		} else if nestedSlice, ok := v.([]interface{}); ok {
			res[i] = escapeSliceElements(nestedSlice)
		} else {
			res[i] = v
		}
	}
	return res
}

func evalFieldValidationRules(t *testing.T, programs []cel.Program, structObj interface{}, jsonFieldName string) bool {
	t.Helper()
	m := mustConvertToMap(t, structObj)
	fieldVal := m[jsonFieldName]
	if fieldVal == nil {
		fieldVal = map[string]interface{}{}
	}
	for _, program := range programs {
		out, _, err := program.Eval(map[string]interface{}{
			"self": fieldVal,
		})
		if err != nil {
			t.Fatalf("CEL evaluation failed: %v", err)
		}
		if out.Value() == false {
			return false
		}
	}
	return true
}

// TestProtobufOrderIsIncreasing automatically checks that for every struct in
// types.go, the protobuf field numbers are in strictly increasing order.
// This test works by parsing the source file and inspecting the AST, so it
// doesn't need to be manually updated when new structs are added.
func TestProtobufOrderIsIncreasing(t *testing.T) {
	fset := token.NewFileSet()
	// The path is relative to the package directory.
	node, err := parser.ParseFile(fset, "types.go", typesGoSource, 0)
	if err != nil {
		t.Fatalf("Failed to parse types.go: %v", err)
	}

	// ast.Inspect traverses the AST of the parsed file.
	ast.Inspect(node, func(n ast.Node) bool {
		// We are looking for type declarations.
		typeSpec, isTypeSpec := n.(*ast.TypeSpec)
		if !isTypeSpec {
			return true // Continue traversal.
		}

		// We are only interested in struct types.
		structType, isStruct := typeSpec.Type.(*ast.StructType)
		if !isStruct {
			return true // Continue traversal.
		}

		// Run a subtest for each struct found.
		t.Run(typeSpec.Name.Name, func(t *testing.T) {
			lastProtobufNum := 0
			// Iterate over all fields in the struct.
			for _, field := range structType.Fields.List {
				if field.Tag == nil {
					continue
				}

				// field.Tag.Value is a raw string like `json:"..." protobuf:"..."`
				// We need to unquote it to handle escape characters.
				tagString, err := strconv.Unquote(field.Tag.Value)
				if err != nil {
					t.Errorf("could not unquote tag for a field in struct %s: %v", typeSpec.Name.Name, err)
					continue
				}

				// Use reflect.StructTag to easily parse the tags.
				protoTag := reflect.StructTag(tagString).Get("protobuf")
				if protoTag == "" {
					continue
				}

				// The protobuf tag is comma-separated, e.g., "bytes,1,opt,name=metadata"
				parts := strings.Split(protoTag, ",")
				if len(parts) < 2 {
					t.Logf("skipping field with unparseable protobuf tag: %s", protoTag)
					continue
				}

				// The second part should be the field number.
				num, err := strconv.Atoi(parts[1])
				if err != nil {
					t.Errorf("could not parse protobuf number from tag: %s", protoTag)
					continue
				}

				// Check if the number is strictly greater than the previous one.
				if num <= lastProtobufNum {
					fieldName := "unknown"
					if len(field.Names) > 0 {
						fieldName = field.Names[0].Name
					}
					t.Errorf("field '%s' has protobuf number %d, which is not greater than the previous number %d", fieldName, num, lastProtobufNum)
				}
				lastProtobufNum = num
			}
		})

		// We've processed this struct, no need to inspect its children nodes.
		return false
	})
}

func TestGpuTopologyValidationRule(t *testing.T) {
	rules := getTypeValidationRules(t, "ComputeClassSpec", "gpu.topology")
	var programs []cel.Program
	for _, rule := range rules {
		programs = append(programs, createCELProgram(t, rule))
	}

	tests := []struct {
		name      string
		input     ComputeClassSpec
		wantValid bool
	}{
		{
			name: "valid:_no_gpu_topology",
			input: ComputeClassSpec{
				Priorities: []Priority{
					{
						MachineFamily: ptr("c3"),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid:_gpu_topology_with_a4x_with_placement",
			input: ComputeClassSpec{
				Priorities: []Priority{
					{
						MachineFamily: ptr("a4x"),
						Gpu: &GPU{
							Topology: "1x72",
						},
						Placement: &Placement{
							PolicyName: "workloadPolicy",
						},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "invalid:_gpu_topology_with_a4x_without_placement",
			input: ComputeClassSpec{
				Priorities: []Priority{
					{
						MachineFamily: ptr("a4x"),
						Gpu: &GPU{
							Topology: "1x72",
						},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "valid:_gpu_topology_with_nvidia-gb200_with_placement",
			input: ComputeClassSpec{
				Priorities: []Priority{
					{
						Gpu: &GPU{
							Type:     "nvidia-gb200",
							Topology: "1x72",
						},
						Placement: &Placement{
							PolicyName: "workloadPolicy",
						},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "invalid:_gpu_topology_with_nvidia-gb200_without_policy",
			input: ComputeClassSpec{
				Priorities: []Priority{
					{
						Gpu: &GPU{
							Type:     "nvidia-gb200",
							Topology: "1x72",
						},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "valid:_gpu_topology_with_a5x_with_placement",
			input: ComputeClassSpec{
				Priorities: []Priority{
					{
						MachineFamily: ptr("a5x"),
						Gpu:           &GPU{Topology: "1x72"},
						Placement:     &Placement{PolicyName: "workloadPolicy"},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid:_gpu_topology_with_a5x_machine_type_with_placement",
			input: ComputeClassSpec{
				Priorities: []Priority{
					{
						MachineType: ptr("a5x-highgpu-4g-metal"),
						Gpu:         &GPU{Topology: "1x72"},
						Placement:   &Placement{PolicyName: "workloadPolicy"},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "invalid:_gpu_topology_with_c3_machine_type",
			input: ComputeClassSpec{
				Priorities: []Priority{
					{
						MachineType: ptr("c3-standard-4"),
						Gpu:         &GPU{Topology: "1x72"},
						Placement:   &Placement{PolicyName: "workloadPolicy"},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "valid:_gpu_topology_with_nvidia-vr200_with_placement",
			input: ComputeClassSpec{
				Priorities: []Priority{
					{
						Gpu:       &GPU{Type: "nvidia-vr200", Topology: "1x72"},
						Placement: &Placement{PolicyName: "workloadPolicy"},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid:_nvidia-gb200_with_policy_without_topology",
			input: ComputeClassSpec{
				Priorities: []Priority{
					{
						MachineFamily: ptr("a4x"),
						Gpu: &GPU{
							Type: "nvidia-gb200",
						},
						Placement: &Placement{
							PolicyName: "workloadPolicy",
						},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "invalid:_gpu_topology_with_c3",
			input: ComputeClassSpec{
				Priorities: []Priority{
					{
						MachineFamily: ptr("c3"),
						Gpu: &GPU{
							Topology: "1x72",
						},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid:_gpu_topology_with_other_gpu_type",
			input: ComputeClassSpec{
				Priorities: []Priority{
					{
						Gpu: &GPU{
							Type:     "nvidia-h100-80gb",
							Topology: "1x72",
						},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "valid:_gpu_without_topology",
			input: ComputeClassSpec{
				Priorities: []Priority{
					{
						MachineFamily: ptr("c3"),
						Gpu: &GPU{
							Type: "nvidia-h100-80gb",
						},
					},
				},
			},
			wantValid: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isValid := true
			for _, program := range programs {
				out, _, err := program.Eval(map[string]interface{}{
					"self": mustConvertToMap(t, tc.input),
				})

				if err != nil {
					t.Fatalf("CEL evaluation failed: %v", err)
				}
				if out.Value() == false {
					isValid = false
					break
				}
			}

			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}
}

func TestSEVValidationRule(t *testing.T) {
	rules := getTypeValidationRules(t, "ComputeClassSpec", "SEV")
	var programs []cel.Program
	for _, rule := range rules {
		programs = append(programs, createCELProgram(t, rule))
	}

	tests := []struct {
		name      string
		input     ComputeClassSpec
		wantValid bool
	}{
		{
			name: "valid: sev with n2d machine family",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "SEV",
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("n2d"),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: sev with c2d machine family",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "SEV",
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("c2d"),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: sev with c3d machine family",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "SEV",
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("c3d"),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: sev with c4d machine family",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "SEV",
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("c4d"),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "invalid: sev with g4 machine family and nvidia-rtx-pro-6000 gpu",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "SEV",
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("g4"),
						Gpu: &GPU{
							Type: "nvidia-rtx-pro-6000",
						},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: sev with g4 machine family and no gpu",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "SEV",
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("g4"),
					},
				},
			},
			wantValid: false,
		},
		{
			name: "valid: sev with g4-standard-48 machine type and nvidia-rtx-pro-6000 gpu",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "SEV",
				},
				Priorities: []Priority{
					{
						MachineType: ptr("g4-standard-48"),
						Gpu: &GPU{
							Type: "nvidia-rtx-pro-6000",
						},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "invalid: sev with unsupported machine family",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "SEV",
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("n2"),
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: sev with g4 machine family but unsupported gpu",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "SEV",
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("g4"),
						Gpu: &GPU{
							Type: "nvidia-h100-80gb",
						},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: sev with g4-standard-16 machine type",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "SEV",
				},
				Priorities: []Priority{
					{
						MachineType: ptr("g4-standard-16"),
					},
				},
			},
			wantValid: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isValid := true
			for _, program := range programs {
				out, _, err := program.Eval(map[string]interface{}{
					"self": mustConvertToMap(t, tc.input),
				})

				if err != nil {
					t.Fatalf("CEL evaluation failed: %v", err)
				}
				if out.Value() == false {
					isValid = false
					break
				}
			}

			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}
}

func TestTDXValidationRule(t *testing.T) {
	rules := getTypeValidationRules(t, "ComputeClassSpec", "TDX")
	var programs []cel.Program
	for _, rule := range rules {
		programs = append(programs, createCELProgram(t, rule))
	}

	tests := []struct {
		name      string
		input     ComputeClassSpec
		wantValid bool
	}{
		{
			name: "valid:_tdx_with_c3_machine_family",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "TDX",
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("c3"),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid:_tdx_with_c4_machine_family",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "TDX",
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("c4"),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid:_tdx_with_c3_standard_machine_type",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "TDX",
				},
				Priorities: []Priority{
					{
						MachineType: ptr("c3-standard-4"),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid:_tdx_with_c3_highcpu_machine_type",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "TDX",
				},
				Priorities: []Priority{
					{
						MachineType: ptr("c3-highcpu-4"),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid:_tdx_with_c3_highmem_machine_type",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "TDX",
				},
				Priorities: []Priority{
					{
						MachineType: ptr("c3-highmem-4"),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid:_tdx_with_c4_standard_machine_type",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "TDX",
				},
				Priorities: []Priority{
					{
						MachineType: ptr("c4-standard-4"),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid:_tdx_with_a3_highgpu_1g_machine_type",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "TDX",
				},
				Priorities: []Priority{
					{
						MachineType: ptr("a3-highgpu-1g"),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid:_tdx_with_a4_machine_family",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "TDX",
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("a4"),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid:_tdx_with_a4_highgpu_8g_machine_type",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "TDX",
				},
				Priorities: []Priority{
					{
						MachineType: ptr("a4-highgpu-8g"),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid:_tdx_with_b200_gpu",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "TDX",
				},
				Priorities: []Priority{
					{
						Gpu: &GPU{
							Type: "nvidia-b200",
						},
						MachineFamily: ptr("a4"),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid:_tdx_with_a4_and_b200_gpu",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "TDX",
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("a4"),
						Gpu: &GPU{
							Type: "nvidia-b200",
						},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "invalid:_tdx_with_unsupported_machine_family_and_supported_gpu",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "TDX",
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("n2"),
						Gpu: &GPU{
							Type: "nvidia-h100-80gb",
						},
					},
				},
			},
			wantValid: false, // might evaluate to true due to the bug
		},
		{
			name: "valid:_tdx_with_c3_and_h100_gpu",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "TDX",
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("c3"),
						Gpu: &GPU{
							Type: "nvidia-h100-80gb",
						},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "invalid:_tdx_with_a3_and_b200_gpu",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "TDX",
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("a3"),
						Gpu: &GPU{
							Type: "nvidia-b200",
						},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid:_tdx_with_a4_and_h100_gpu",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "TDX",
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("a4"),
						Gpu: &GPU{
							Type: "nvidia-h100-80gb",
						},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid:_tdx_with_a4_and_v100_gpu",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "TDX",
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("a4"),
						Gpu: &GPU{
							Type: "nvidia-tesla-v100",
						},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid:_tdx_with_c3_and_b200_gpu",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "TDX",
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("c3"),
						Gpu: &GPU{
							Type: "nvidia-b200",
						},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid:_tdx_with_c3_highcpu_and_b200_gpu",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "TDX",
				},
				Priorities: []Priority{
					{
						MachineType: ptr("c3-highcpu-4"),
						Gpu: &GPU{
							Type: "nvidia-b200",
						},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid:_tdx_with_c3_highmem_and_b200_gpu",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "TDX",
				},
				Priorities: []Priority{
					{
						MachineType: ptr("c3-highmem-4"),
						Gpu: &GPU{
							Type: "nvidia-b200",
						},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid:_tdx_with_n2_and_h100_gpu",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "TDX",
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("n2"),
						Gpu: &GPU{
							Type: "nvidia-h100-80gb",
						},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid:_tdx_with_unsupported_machine_family",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "TDX",
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("n2"),
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid:_tdx_with_unsupported_machine_type",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "TDX",
				},
				Priorities: []Priority{
					{
						MachineType: ptr("n2-standard-4"),
					},
				},
			},
			wantValid: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isValid := true
			for _, program := range programs {
				out, _, err := program.Eval(map[string]interface{}{
					"self": mustConvertToMap(t, tc.input),
				})

				if err != nil {
					t.Fatalf("CEL evaluation failed: %v", err)
				}
				if out.Value() == false {
					isValid = false
					break
				}
			}

			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}
}

func TestMinimumCapacityValidationRule(t *testing.T) {
	specRules := getTypeValidationRules(t, "ComputeClassSpec", "Spec-level MinimumCapacity")
	priorityRules := getTypeValidationRules(t, "Priority", "Priority-level MinimumCapacity")

	var specPrograms []cel.Program
	for _, rule := range specRules {
		specPrograms = append(specPrograms, createCELProgram(t, rule))
	}

	var priorityPrograms []cel.Program
	for _, rule := range priorityRules {
		priorityPrograms = append(priorityPrograms, createCELProgram(t, rule))
	}

	specTests := []struct {
		name      string
		input     ComputeClassSpec
		wantValid bool
	}{
		{
			name: "valid:_no_spec_level_min_capacity",
			input: ComputeClassSpec{
				Priorities: []Priority{
					{
						MachineFamily: ptr("n1"),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid:_spec_level_min_capacity_with_machineType",
			input: ComputeClassSpec{
				MinimumCapacity: &MinimumCapacity{
					TargetNodeCount: ptr(1),
				},
				Priorities: []Priority{
					{
						MachineType: ptr("n1-standard-1"),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid:_spec_level_min_capacity_with_gpu",
			input: ComputeClassSpec{
				MinimumCapacity: &MinimumCapacity{
					TargetNodeCount: ptr(1),
				},
				Priorities: []Priority{
					{
						Gpu: &GPU{
							Type: "nvidia-tesla-t4",
						},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid:_spec_level_min_capacity_with_tpu",
			input: ComputeClassSpec{
				MinimumCapacity: &MinimumCapacity{
					TargetNodeCount: ptr(1),
				},
				Priorities: []Priority{
					{
						Tpu: &TPU{
							Type: "v3-8",
						},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid:_spec_level_min_capacity_with_specific_reservation",
			input: ComputeClassSpec{
				MinimumCapacity: &MinimumCapacity{
					TargetNodeCount: ptr(1),
				},
				Priorities: []Priority{
					{
						Reservations: &Reservations{
							Affinity: ReservationAffinity("Specific"),
						},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "invalid:_spec_level_min_capacity_with_missing_machine_spec",
			input: ComputeClassSpec{
				MinimumCapacity: &MinimumCapacity{
					TargetNodeCount: ptr(1),
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("n1"),
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid:_spec_level_min_capacity_with_none_reservation",
			input: ComputeClassSpec{
				MinimumCapacity: &MinimumCapacity{
					TargetNodeCount: ptr(1),
				},
				Priorities: []Priority{
					{
						Reservations: &Reservations{
							Affinity: ReservationAffinity("None"),
						},
					},
				},
			},
			wantValid: false,
		},
	}

	priorityTests := []struct {
		name      string
		input     Priority
		wantValid bool
	}{
		{
			name: "valid:_no_priority_level_min_capacity",
			input: Priority{
				MachineFamily: ptr("n1"),
			},
			wantValid: true,
		},
		{
			name: "valid:_priority_level_min_capacity_with_machineType",
			input: Priority{
				MinimumCapacity: &MinimumCapacity{
					TargetNodeCount: ptr(1),
				},
				MachineType: ptr("n1-standard-1"),
			},
			wantValid: true,
		},
		{
			name: "valid:_priority_level_min_capacity_with_gpu",
			input: Priority{
				MinimumCapacity: &MinimumCapacity{
					TargetNodeCount: ptr(1),
				},
				Gpu: &GPU{
					Type: "nvidia-tesla-t4",
				},
			},
			wantValid: true,
		},
		{
			name: "valid:_priority_level_min_capacity_with_tpu",
			input: Priority{
				MinimumCapacity: &MinimumCapacity{
					TargetNodeCount: ptr(1),
				},
				Tpu: &TPU{
					Type: "v3-8",
				},
			},
			wantValid: true,
		},
		{
			name: "valid:_priority_level_min_capacity_with_specific_reservation",
			input: Priority{
				MinimumCapacity: &MinimumCapacity{
					TargetNodeCount: ptr(1),
				},
				Reservations: &Reservations{
					Affinity: ReservationAffinity("Specific"),
				},
			},
			wantValid: true,
		},
		{
			name: "invalid:_priority_level_min_capacity_with_missing_machine_spec",
			input: Priority{
				MinimumCapacity: &MinimumCapacity{
					TargetNodeCount: ptr(1),
				},
				MachineFamily: ptr("n1"),
			},
			wantValid: false,
		},
	}

	for _, tc := range specTests {
		t.Run("Spec/"+tc.name, func(t *testing.T) {
			isValid := true
			for _, program := range specPrograms {
				out, _, err := program.Eval(map[string]interface{}{
					"self": mustConvertToMap(t, tc.input),
				})
				if err != nil {
					t.Fatalf("CEL evaluation failed: %v", err)
				}
				if out.Value() == false {
					isValid = false
					break
				}
			}
			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}

	for _, tc := range priorityTests {
		t.Run("Priority/"+tc.name, func(t *testing.T) {
			isValid := true
			for _, program := range priorityPrograms {
				out, _, err := program.Eval(map[string]interface{}{
					"self": mustConvertToMap(t, tc.input),
				})
				if err != nil {
					t.Fatalf("CEL evaluation failed: %v", err)
				}
				if out.Value() == false {
					isValid = false
					break
				}
			}
			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}

}

func TestNodepoolValidationRule(t *testing.T) {
	rules := getTypeValidationRules(t, "Priority", "Nodepool field cannot be set along with other nodepool configuration fields")
	var programs []cel.Program
	for _, rule := range rules {
		programs = append(programs, createCELProgram(t, rule))
	}

	tests := []struct {
		name      string
		input     Priority
		wantValid bool
	}{
		{
			name: "valid:_no_nodepools",
			input: Priority{
				MachineFamily: ptr("n1"),
			},
			wantValid: true,
		},
		{
			name: "valid:_only_nodepools",
			input: Priority{
				Nodepools: []string{"pool1", "pool2"},
			},
			wantValid: true,
		},
		{
			name: "valid:_nodepools_and_allocationStrategy",
			input: Priority{
				Nodepools:          []string{"pool1"},
				AllocationStrategy: ptr(AllocationStrategy("lowest-cost")),
			},
			wantValid: true,
		},
		{
			name: "valid:_nodepools_and_priorityScore",
			input: Priority{
				Nodepools:     []string{"pool1"},
				PriorityScore: ptr(100),
			},
			wantValid: true,
		},
		{
			name: "valid:_nodepools_allocationStrategy_and_priorityScore",
			input: Priority{
				Nodepools:          []string{"pool1"},
				AllocationStrategy: ptr(AllocationStrategy("lowest-cost")),
				PriorityScore:      ptr(100),
			},
			wantValid: true,
		},
		{
			name: "invalid:_nodepools_and_machineFamily",
			input: Priority{
				Nodepools:     []string{"pool1"},
				MachineFamily: ptr("n1"),
			},
			wantValid: false,
		},
		{
			name: "invalid:_nodepools_allocationStrategy_and_machineType",
			input: Priority{
				Nodepools:          []string{"pool1"},
				AllocationStrategy: ptr(AllocationStrategy("lowest-cost")),
				MachineType:        ptr("n1-standard-1"),
			},
			wantValid: false,
		},
		{
			name: "invalid:_nodepools_and_gpu",
			input: Priority{
				Nodepools: []string{"pool1"},
				Gpu: &GPU{
					Type: "nvidia-tesla-t4",
				},
			},
			wantValid: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isValid := true
			for _, program := range programs {
				out, _, err := program.Eval(map[string]interface{}{
					"self": mustConvertToMap(t, tc.input),
				})

				if err != nil {
					t.Fatalf("CEL evaluation failed: %v", err)
				}
				if out.Value() == false {
					isValid = false
					break
				}
			}
			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}
}

func TestInstanceMetadataValidationRule(t *testing.T) {
	t.Run("NodePoolConfig", func(t *testing.T) {
		rules := getFieldValidationRules(t, "NodePoolConfig", "instanceMetadata")
		var programs []cel.Program
		for _, rule := range rules {
			programs = append(programs, createCELProgram(t, rule))
		}

		tests := []struct {
			name      string
			input     NodePoolConfig
			wantValid bool
		}{
			{
				name: "valid metadata",
				input: NodePoolConfig{
					InstanceMetadata: map[string]string{
						"valid-key_1": "valid-value",
					},
				},
				wantValid: true,
			},
			{
				name: "invalid key format (contains space)",
				input: NodePoolConfig{
					InstanceMetadata: map[string]string{
						"invalid key": "value",
					},
				},
				wantValid: false,
			},
			{
				name: "valid key starting with dash",
				input: NodePoolConfig{
					InstanceMetadata: map[string]string{
						"-valid-key": "valid-value",
					},
				},
				wantValid: true,
			},
			{
				name: "invalid key format (contains colon)",
				input: NodePoolConfig{
					InstanceMetadata: map[string]string{
						"invalid:key": "value",
					},
				},
				wantValid: false,
			},
			{
				name: "invalid key format (contains at sign)",
				input: NodePoolConfig{
					InstanceMetadata: map[string]string{
						"invalid@key": "value",
					},
				},
				wantValid: false,
			},
			{
				name: "oversized key (128 characters or more)",
				input: NodePoolConfig{
					InstanceMetadata: map[string]string{
						strings.Repeat("a", 128): "value",
					},
				},
				wantValid: false,
			},
			{
				name: "valid key size (127 characters)",
				input: NodePoolConfig{
					InstanceMetadata: map[string]string{
						strings.Repeat("a", 127): "value",
					},
				},
				wantValid: true,
			},
			{
				name: "oversized value (more than 32768 characters)",
				input: NodePoolConfig{
					InstanceMetadata: map[string]string{
						"key": strings.Repeat("a", 32769),
					},
				},
				wantValid: false,
			},
			{
				name: "valid value size (exactly 32768 characters)",
				input: NodePoolConfig{
					InstanceMetadata: map[string]string{
						"key": strings.Repeat("a", 32768),
					},
				},
				wantValid: true,
			},
			{
				name: "reserved key (cluster-location)",
				input: NodePoolConfig{
					InstanceMetadata: map[string]string{
						"cluster-location": "value",
					},
				},
				wantValid: false,
			},
			{
				name: "reserved key (windows-startup-script-ps1)",
				input: NodePoolConfig{
					InstanceMetadata: map[string]string{
						"windows-startup-script-ps1": "value",
					},
				},
				wantValid: false,
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				isValid := evalFieldValidationRules(t, programs, tc.input, "instanceMetadata")
				if isValid != tc.wantValid {
					t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
				}
			})
		}
	})

	t.Run("Priority", func(t *testing.T) {
		rules := getFieldValidationRules(t, "Priority", "instanceMetadata")
		var programs []cel.Program
		for _, rule := range rules {
			programs = append(programs, createCELProgram(t, rule))
		}

		tests := []struct {
			name      string
			input     Priority
			wantValid bool
		}{
			{
				name: "valid metadata",
				input: Priority{
					InstanceMetadata: map[string]string{
						"valid-key_1": "valid-value",
					},
				},
				wantValid: true,
			},
			{
				name: "invalid key format (contains space)",
				input: Priority{
					InstanceMetadata: map[string]string{
						"invalid key": "value",
					},
				},
				wantValid: false,
			},
			{
				name: "valid key starting with dash",
				input: Priority{
					InstanceMetadata: map[string]string{
						"-valid-key": "valid-value",
					},
				},
				wantValid: true,
			},
			{
				name: "invalid key format (contains colon)",
				input: Priority{
					InstanceMetadata: map[string]string{
						"invalid:key": "value",
					},
				},
				wantValid: false,
			},
			{
				name: "invalid key format (contains at sign)",
				input: Priority{
					InstanceMetadata: map[string]string{
						"invalid@key": "value",
					},
				},
				wantValid: false,
			},
			{
				name: "oversized key (128 characters or more)",
				input: Priority{
					InstanceMetadata: map[string]string{
						strings.Repeat("a", 128): "value",
					},
				},
				wantValid: false,
			},
			{
				name: "valid key size (127 characters)",
				input: Priority{
					InstanceMetadata: map[string]string{
						strings.Repeat("a", 127): "value",
					},
				},
				wantValid: true,
			},
			{
				name: "oversized value (more than 32768 characters)",
				input: Priority{
					InstanceMetadata: map[string]string{
						"key": strings.Repeat("a", 32769),
					},
				},
				wantValid: false,
			},
			{
				name: "valid value size (exactly 32768 characters)",
				input: Priority{
					InstanceMetadata: map[string]string{
						"key": strings.Repeat("a", 32768),
					},
				},
				wantValid: true,
			},
			{
				name: "reserved key (cluster-location)",
				input: Priority{
					InstanceMetadata: map[string]string{
						"cluster-location": "value",
					},
				},
				wantValid: false,
			},
			{
				name: "reserved key (windows-startup-script-ps1)",
				input: Priority{
					InstanceMetadata: map[string]string{
						"windows-startup-script-ps1": "value",
					},
				},
				wantValid: false,
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				isValid := evalFieldValidationRules(t, programs, tc.input, "instanceMetadata")
				if isValid != tc.wantValid {
					t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
				}
			})
		}
	})
}

func TestComputeClassStatusJSON(t *testing.T) {
	tests := []struct {
		name     string
		status   ComputeClassStatus
		wantJSON string
	}{
		{
			name:     "nil fields",
			status:   ComputeClassStatus{},
			wantJSON: `{}`,
		},
		{
			name: "empty slice fields",
			status: ComputeClassStatus{
				Conditions:       []metav1.Condition{},
				PriorityStatuses: []PriorityStatus{},
				ResourceInfo:     []ResourceInfo{},
			},
			wantJSON: `{}`,
		},
		{
			name: "non-empty fields",
			status: ComputeClassStatus{
				PriorityStatuses: []PriorityStatus{
					{
						Identifier: "p1",
					},
				},
			},
			wantJSON: `{"priorityStatuses":[{"identifier":"p1","conditions":null,"resourceInfo":null}]}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotBytes, err := json.Marshal(tc.status)
			if err != nil {
				t.Fatalf("json.Marshal failed: %v", err)
			}
			got := string(gotBytes)
			if got != tc.wantJSON {
				t.Errorf("json.Marshal() = %s, want %s", got, tc.wantJSON)
			}
		})
	}
}

func TestNodePoolConfigJSON(t *testing.T) {
	tests := []struct {
		name     string
		config   NodePoolConfig
		wantJSON string
	}{
		{
			name:     "zero config - omits dra and tpu",
			config:   NodePoolConfig{},
			wantJSON: `{}`,
		},
		{
			name: "unrelated field set - omits dra and tpu",
			config: NodePoolConfig{
				ImageType: "cos_containerd",
			},
			wantJSON: `{"imageType":"cos_containerd"}`,
		},
		{
			name: "dra networking enabled - includes dra",
			config: NodePoolConfig{
				Dra: Dra{
					Networking: NetworkingDra{
						Enabled: true,
					},
				},
			},
			wantJSON: `{"dra":{"networking":{"enabled":true}}}`,
		},
		{
			name: "tpu driver mode set - includes tpu",
			config: NodePoolConfig{
				Tpu: GoogleTpu{
					DriverMode: TpuDriverModeDevicePlugin,
				},
			},
			wantJSON: `{"tpu":{"driverMode":"DevicePlugin"}}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotBytes, err := json.Marshal(tc.config)
			if err != nil {
				t.Fatalf("json.Marshal failed: %v", err)
			}
			got := string(gotBytes)
			if got != tc.wantJSON {
				t.Errorf("json.Marshal() = %s, want %s", got, tc.wantJSON)
			}
		})
	}
}

func TestDraJSON(t *testing.T) {
	tests := []struct {
		name     string
		dra      Dra
		wantJSON string
	}{
		{
			name:     "zero networking - omits networking",
			dra:      Dra{},
			wantJSON: `{}`,
		},
		{
			name: "networking enabled - includes networking",
			dra: Dra{
				Networking: NetworkingDra{
					Enabled: true,
				},
			},
			wantJSON: `{"networking":{"enabled":true}}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotBytes, err := json.Marshal(tc.dra)
			if err != nil {
				t.Fatalf("json.Marshal failed: %v", err)
			}
			got := string(gotBytes)
			if got != tc.wantJSON {
				t.Errorf("json.Marshal() = %s, want %s", got, tc.wantJSON)
			}
		})
	}
}

// TestOptionalStructFieldsHaveOmitZero ensures optional non-pointer struct
// fields under ComputeClassSpec and ComputeClassStatus carry omitzero
// alongside omitempty. Go's encoding/json ignores omitempty on value structs,
// so without omitzero, Go emits empty objects that fail strict CRD decoding on
// older GKE versions.
func TestOptionalStructFieldsHaveOmitZero(t *testing.T) {
	apiPkg := reflect.TypeFor[ComputeClass]().PkgPath()
	visited := make(map[reflect.Type]bool)

	var inspect func(rt reflect.Type)
	inspect = func(rt reflect.Type) {
		for rt.Kind() == reflect.Pointer || rt.Kind() == reflect.Slice || rt.Kind() == reflect.Array || rt.Kind() == reflect.Map {
			rt = rt.Elem()
		}
		if rt.Kind() != reflect.Struct || (rt.PkgPath() != "" && rt.PkgPath() != apiPkg) || visited[rt] {
			return
		}
		visited[rt] = true

		for i := range rt.NumField() {
			field := rt.Field(i)
			if !field.IsExported() {
				continue
			}
			jsonTag := field.Tag.Get("json")
			if jsonTag == "-" {
				continue
			}
			if jsonTag == "" {
				inspect(field.Type)
				continue
			}
			parts := strings.Split(jsonTag, ",")
			tagName, opts := parts[0], parts[1:]
			if field.Type.Kind() == reflect.Struct && !(field.Anonymous && tagName == "") {
				hasOmitEmpty := slices.Contains(opts, "omitempty")
				hasOmitZero := slices.Contains(opts, "omitzero")
				if hasOmitEmpty && !hasOmitZero {
					t.Errorf("%s.%s: optional non-pointer struct field has json tag %q without omitzero; use a pointer or add omitzero", rt.Name(), field.Name, jsonTag)
				}
				if hasOmitZero && !hasOmitEmpty {
					t.Errorf("%s.%s: non-pointer struct field has json tag %q with omitzero but without omitempty; keep omitempty for Kubernetes schema tooling", rt.Name(), field.Name, jsonTag)
				}
			}
			inspect(field.Type)
		}
	}

	inspect(reflect.TypeFor[ComputeClassSpec]())
	inspect(reflect.TypeFor[ComputeClassStatus]())
}

// TestComputeClassNameLengthValidationRule checks the rule on metadata.name.
// The name is used as the value of the cloud.google.com/compute-class label, so
// a new ComputeClass can have at most 63 characters. ComputeClasses created
// before the rule existed may have longer names, and the rule must still accept
// their updates (spec, labels, status, finalizer removal) so they can be
// cleaned up.
func TestComputeClassNameLengthValidationRule(t *testing.T) {
	rules := getTypeValidationRules(t, "ComputeClass", "ComputeClass name must be no more than 63 characters")
	var programs []cel.Program
	for _, rule := range rules {
		programs = append(programs, createCELProgram(t, rule))
	}

	tests := []struct {
		name   string
		ccName string
		// update means the ComputeClass is already stored with a finalizer and
		// the update removes it, so oldSelf is set and differs from self.
		update    bool
		wantValid bool
	}{
		{
			name:      "valid:_create_63_chars",
			ccName:    "cc-" + strings.Repeat("a", 60),
			wantValid: true,
		},
		{
			name:      "invalid:_create_64_chars",
			ccName:    "cc-" + strings.Repeat("b", 61),
			wantValid: false,
		},
		{
			name:      "invalid:_create_253_chars",
			ccName:    "cc-" + strings.Repeat("c", 250),
			wantValid: false,
		},
		{
			name:      "valid:_remove_finalizer_from_existing_64_chars",
			ccName:    "cc-" + strings.Repeat("d", 61),
			update:    true,
			wantValid: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cc := &ComputeClass{ObjectMeta: metav1.ObjectMeta{Name: tc.ccName}}
			self := mustConvertToMap(t, cc)
			oldSelf := types.OptionalNone
			if tc.update {
				stored := cc.DeepCopy()
				stored.Finalizers = []string{"example.com/hold"}
				oldSelf = types.OptionalOf(types.DefaultTypeAdapter.NativeToValue(mustConvertToMap(t, stored)))
			}
			isValid := true
			for _, program := range programs {
				out, _, err := program.Eval(map[string]any{
					"self":    self,
					"oldSelf": oldSelf,
				})
				if err != nil {
					t.Fatalf("CEL evaluation failed: %v", err)
				}
				if out.Value() == false {
					isValid = false
					break
				}
			}
			if isValid != tc.wantValid {
				t.Errorf("Validation result for %d-char name = %v, want %v", len(tc.ccName), isValid, tc.wantValid)
			}
		})
	}
}

func TestAcceleratorNetworkProfileValidationRule(t *testing.T) {
	rules := getTypeValidationRules(t, "Priority", "acceleratorNetworkProfile")
	var programs []cel.Program
	for _, rule := range rules {
		programs = append(programs, createCELProgram(t, rule))
	}

	tests := []struct {
		name      string
		input     string
		wantValid bool
	}{
		{
			name:      "valid:_auto",
			input:     "auto",
			wantValid: true,
		},
		{
			name:      "valid:_auto_prefix",
			input:     "auto-profile",
			wantValid: true,
		},
		{
			name:      "valid:_standalone_profile_name",
			input:     "my-gpu-profile",
			wantValid: true,
		},
		{
			name:      "valid:_single_letter",
			input:     "a",
			wantValid: true,
		},
		{
			name:      "valid:_max_length_63",
			input:     "a12345678901234567890123456789012345678901234567890123456789012",
			wantValid: true,
		},
		{
			name:      "invalid:_uppercase",
			input:     "AUTO",
			wantValid: false,
		},
		{
			name:      "invalid:_starts_with_number",
			input:     "1-profile",
			wantValid: false,
		},
		{
			name:      "invalid:_starts_with_hyphen",
			input:     "-profile",
			wantValid: false,
		},
		{
			name:      "invalid:_ends_with_hyphen",
			input:     "profile-",
			wantValid: false,
		},
		{
			name:      "invalid:_too_long_64_chars",
			input:     "a123456789012345678901234567890123456789012345678901234567890123",
			wantValid: false,
		},
		{
			name:      "invalid:_empty_string",
			input:     "",
			wantValid: false,
		},
		{
			name:      "invalid:_auto_prefix_trailing_hyphen",
			input:     "auto-",
			wantValid: false,
		},
		{
			name:      "invalid:_auto_prefix_special_chars",
			input:     "auto-!@#",
			wantValid: false,
		},
		{
			name:      "invalid:_auto_prefix_uppercase",
			input:     "auto-PROFILE",
			wantValid: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isValid := true
			for _, program := range programs {
				out, _, err := program.Eval(map[string]interface{}{
					"self": tc.input,
				})
				if err != nil {
					t.Fatalf("CEL evaluation failed: %v", err)
				}
				if out.Value() == false {
					isValid = false
					break
				}
			}

			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}
}

func TestSandboxMicrovmNestedVirtualizationValidationRule(t *testing.T) {
	rules := getTypeValidationRules(t, "ComputeClassSpec", "microvm")
	if len(rules) == 0 {
		t.Fatalf("No validation rules found for microvm")
	}
	var programs []cel.Program
	for _, rule := range rules {
		programs = append(programs, createCELProgram(t, rule))
	}

	tests := []struct {
		name      string
		input     ComputeClassSpec
		wantValid bool
	}{
		{
			name: "valid: no nodePoolConfig",
			input: ComputeClassSpec{
				Priorities: []Priority{
					{
						MachineFamily: ptr("c3"),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: nodePoolConfig without sandbox",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ImageType: "cos_containerd",
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("c3"),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: sandbox type gvisor without enableNestedVirtualization",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					Sandbox: &Sandbox{
						Type: "gvisor",
					},
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("c3"),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: sandbox type gvisor with enableNestedVirtualization false",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					Sandbox: &Sandbox{
						Type: "gvisor",
					},
				},
				Priorities: []Priority{
					{
						MachineFamily:              ptr("c3"),
						EnableNestedVirtualization: ptr(false),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: microvm sandbox with enableNestedVirtualization true in priorityDefaults",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					Sandbox: &Sandbox{
						Type: "microvm",
					},
				},
				PriorityDefaults: &PriorityDefaults{
					EnableNestedVirtualization: ptr(true),
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("c3"),
					},
					{
						MachineFamily: ptr("c4"),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: microvm sandbox with enableNestedVirtualization true in each priority",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					Sandbox: &Sandbox{
						Type: "microvm",
					},
				},
				Priorities: []Priority{
					{
						MachineFamily:              ptr("c3"),
						EnableNestedVirtualization: ptr(true),
					},
					{
						MachineFamily:              ptr("n2"),
						EnableNestedVirtualization: ptr(true),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: microvm sandbox with enableNestedVirtualization true in priorityDefaults and explicitly true in priority",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					Sandbox: &Sandbox{
						Type: "microvm",
					},
				},
				PriorityDefaults: &PriorityDefaults{
					EnableNestedVirtualization: ptr(true),
				},
				Priorities: []Priority{
					{
						MachineFamily:              ptr("c3"),
						EnableNestedVirtualization: ptr(true),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "invalid: microvm sandbox with empty priorities and enableNestedVirtualization true in priorityDefaults",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					Sandbox: &Sandbox{
						Type: "microvm",
					},
				},
				PriorityDefaults: &PriorityDefaults{
					EnableNestedVirtualization: ptr(true),
				},
				Priorities: []Priority{},
			},
			wantValid: false,
		},
		{
			name: "invalid: microvm sandbox with omitted priorities",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					Sandbox: &Sandbox{
						Type: "microvm",
					},
				},
				PriorityDefaults: &PriorityDefaults{
					EnableNestedVirtualization: ptr(true),
				},
			},
			wantValid: false,
		},
		{
			name: "valid: microvm sandbox with nodepools priority and no enableNestedVirtualization",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					Sandbox: &Sandbox{
						Type: "microvm",
					},
				},
				Priorities: []Priority{
					{
						Nodepools: []string{"existing-microvm-pool"},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: microvm sandbox with nodepools priority and valid autoprovisioning priority",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					Sandbox: &Sandbox{
						Type: "microvm",
					},
				},
				Priorities: []Priority{
					{
						Nodepools: []string{"existing-microvm-pool"},
					},
					{
						MachineFamily:              ptr("c3"),
						EnableNestedVirtualization: ptr(true),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "invalid: microvm sandbox with empty priorities without priorityDefaults",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					Sandbox: &Sandbox{
						Type: "microvm",
					},
				},
				Priorities: []Priority{},
			},
			wantValid: false,
		},
		{
			name: "invalid: microvm sandbox with empty priorities and enableNestedVirtualization false in priorityDefaults",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					Sandbox: &Sandbox{
						Type: "microvm",
					},
				},
				PriorityDefaults: &PriorityDefaults{
					EnableNestedVirtualization: ptr(false),
				},
				Priorities: []Priority{},
			},
			wantValid: false,
		},
		{
			name: "invalid: microvm sandbox without enableNestedVirtualization",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					Sandbox: &Sandbox{
						Type: "microvm",
					},
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("c3"),
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: microvm sandbox with nodepools priority and invalid autoprovisioning priority",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					Sandbox: &Sandbox{
						Type: "microvm",
					},
				},
				Priorities: []Priority{
					{
						Nodepools: []string{"existing-microvm-pool"},
					},
					{
						MachineFamily: ptr("c3"),
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: microvm sandbox with enableNestedVirtualization false in priority",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					Sandbox: &Sandbox{
						Type: "microvm",
					},
				},
				Priorities: []Priority{
					{
						MachineFamily:              ptr("c3"),
						EnableNestedVirtualization: ptr(false),
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: microvm sandbox with enableNestedVirtualization false in priorityDefaults",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					Sandbox: &Sandbox{
						Type: "microvm",
					},
				},
				PriorityDefaults: &PriorityDefaults{
					EnableNestedVirtualization: ptr(false),
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("c3"),
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: microvm sandbox with enableNestedVirtualization true in one priority but missing in another",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					Sandbox: &Sandbox{
						Type: "microvm",
					},
				},
				Priorities: []Priority{
					{
						MachineFamily:              ptr("c3"),
						EnableNestedVirtualization: ptr(true),
					},
					{
						MachineFamily: ptr("c4"),
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: microvm sandbox with enableNestedVirtualization true in priorityDefaults but overridden to false in one priority",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					Sandbox: &Sandbox{
						Type: "microvm",
					},
				},
				PriorityDefaults: &PriorityDefaults{
					EnableNestedVirtualization: ptr(true),
				},
				Priorities: []Priority{
					{
						MachineFamily:              ptr("c3"),
						EnableNestedVirtualization: ptr(true),
					},
					{
						MachineFamily:              ptr("c4"),
						EnableNestedVirtualization: ptr(false),
					},
				},
			},
			wantValid: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isValid := true
			for _, program := range programs {
				out, _, err := program.Eval(map[string]interface{}{
					"self": mustConvertToMap(t, tc.input),
				})

				if err != nil {
					t.Fatalf("CEL evaluation failed: %v", err)
				}
				if out.Value() == false {
					isValid = false
					break
				}
			}

			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}
}

func TestStorageValidationRules(t *testing.T) {
	rules := getTypeValidationRules(t, "Storage", "bootDisk")
	var programs []cel.Program
	for _, rule := range rules {
		programs = append(programs, createCELProgram(t, rule))
	}

	tests := []struct {
		name      string
		input     Storage
		wantValid bool
	}{
		{
			name: "valid: hyperdisk-balanced with both provisioned iops and throughput",
			input: Storage{
				BootDiskType:                  ptr("hyperdisk-balanced"),
				BootDiskProvisionedIops:       ptr[int64](4321),
				BootDiskProvisionedThroughput: ptr[int64](234),
			},
			wantValid: true,
		},
		{
			name: "valid: hyperdisk-balanced without provisioned iops or throughput",
			input: Storage{
				BootDiskType: ptr("hyperdisk-balanced"),
			},
			wantValid: true,
		},
		{
			name: "valid: pd-balanced without provisioned iops or throughput",
			input: Storage{
				BootDiskType: ptr("pd-balanced"),
			},
			wantValid: true,
		},
		{
			name: "valid: omitted disk type without provisioned iops or throughput",
			input: Storage{
				BootDiskSize: ptr(100),
			},
			wantValid: true,
		},
		{
			name:      "valid: empty storage",
			input:     Storage{},
			wantValid: true,
		},
		{
			name: "valid: storage pools with hyperdisk-balanced",
			input: Storage{
				BootDiskType: ptr("hyperdisk-balanced"),
				BootDiskStoragePools: []BootDiskStoragePool{
					{
						Name: "pool-1",
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: storage pools with omitted disk type",
			input: Storage{
				BootDiskStoragePools: []BootDiskStoragePool{
					{
						Name: "pool-1",
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: storage pools with hyperdisk-balanced and provisioned iops and throughput",
			input: Storage{
				BootDiskType:                  ptr("hyperdisk-balanced"),
				BootDiskProvisionedIops:       ptr[int64](4321),
				BootDiskProvisionedThroughput: ptr[int64](234),
				BootDiskStoragePools: []BootDiskStoragePool{
					{
						Name: "pool-1",
					},
				},
			},
			wantValid: true,
		},
		{
			name: "invalid: partial pair with iops but missing throughput",
			input: Storage{
				BootDiskType:            ptr("hyperdisk-balanced"),
				BootDiskProvisionedIops: ptr[int64](4321),
			},
			wantValid: false,
		},
		{
			name: "invalid: partial pair with throughput but missing iops",
			input: Storage{
				BootDiskType:                  ptr("hyperdisk-balanced"),
				BootDiskProvisionedThroughput: ptr[int64](234),
			},
			wantValid: false,
		},
		{
			name: "invalid: pd-balanced with provisioned iops and throughput",
			input: Storage{
				BootDiskType:                  ptr("pd-balanced"),
				BootDiskProvisionedIops:       ptr[int64](4321),
				BootDiskProvisionedThroughput: ptr[int64](234),
			},
			wantValid: false,
		},
		{
			name: "invalid: pd-standard with provisioned iops and throughput",
			input: Storage{
				BootDiskType:                  ptr("pd-standard"),
				BootDiskProvisionedIops:       ptr[int64](4321),
				BootDiskProvisionedThroughput: ptr[int64](234),
			},
			wantValid: false,
		},
		{
			name: "invalid: pd-ssd with provisioned iops and throughput",
			input: Storage{
				BootDiskType:                  ptr("pd-ssd"),
				BootDiskProvisionedIops:       ptr[int64](4321),
				BootDiskProvisionedThroughput: ptr[int64](234),
			},
			wantValid: false,
		},
		{
			name: "invalid: omitted disk type with provisioned iops and throughput",
			input: Storage{
				BootDiskProvisionedIops:       ptr[int64](4321),
				BootDiskProvisionedThroughput: ptr[int64](234),
			},
			wantValid: false,
		},
		{
			name: "invalid: storage pools with pd-balanced",
			input: Storage{
				BootDiskType: ptr("pd-balanced"),
				BootDiskStoragePools: []BootDiskStoragePool{
					{
						Name: "pool-1",
					},
				},
			},
			wantValid: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isValid := true
			for _, program := range programs {
				out, _, err := program.Eval(map[string]interface{}{
					"self": mustConvertToMap(t, tc.input),
				})
				if err != nil {
					t.Fatalf("CEL evaluation failed: %v", err)
				}
				if out.Value() == false {
					isValid = false
					break
				}
			}

			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}
}

func TestStorageLocalSsdEncryptionModeValidationRule(t *testing.T) {
	rules := getTypeValidationRules(t, "Storage", "localSsdEncryptionMode")
	if len(rules) == 0 {
		t.Fatal("Expected at least one validation rule for localSsdEncryptionMode in Storage struct")
	}
	var programs []cel.Program
	for _, rule := range rules {
		programs = append(programs, createCELProgram(t, rule))
	}

	tests := []struct {
		name      string
		input     Storage
		wantValid bool
	}{
		{
			name:      "valid: empty storage",
			input:     Storage{},
			wantValid: true,
		},
		{
			name: "valid: localSSDCount with localSsdEncryptionMode STANDARD_ENCRYPTION",
			input: Storage{
				LocalSSDCount:          ptr(1),
				LocalSSDEncryptionMode: ptr("STANDARD_ENCRYPTION"),
			},
			wantValid: true,
		},
		{
			name: "valid: localSSDCount with localSsdEncryptionMode EPHEMERAL_KEY_ENCRYPTION",
			input: Storage{
				LocalSSDCount:          ptr(2),
				LocalSSDEncryptionMode: ptr("EPHEMERAL_KEY_ENCRYPTION"),
			},
			wantValid: true,
		},
		{
			name: "valid: localSSDCount without localSsdEncryptionMode",
			input: Storage{
				LocalSSDCount: ptr(1),
			},
			wantValid: true,
		},
		{
			name: "invalid: localSsdEncryptionMode without Local SSD storage configured",
			input: Storage{
				LocalSSDEncryptionMode: ptr("STANDARD_ENCRYPTION"),
			},
			wantValid: false,
		},
		{
			name: "invalid: localSsdEncryptionMode with localSSDCount = 0",
			input: Storage{
				LocalSSDCount:          ptr(0),
				LocalSSDEncryptionMode: ptr("STANDARD_ENCRYPTION"),
			},
			wantValid: false,
		},
		{
			name: "valid: ephemeralStorageLocalSsdConfig with localSsdEncryptionMode",
			input: Storage{
				EphemeralStorageLocalSsdConfig: &EphemeralStorageLocalSsdConfig{
					LocalSSDCount: ptr(2),
				},
				LocalSSDEncryptionMode: ptr("STANDARD_ENCRYPTION"),
			},
			wantValid: true,
		},
		{
			name: "valid: ephemeralStorageLocalSsdConfig without localSSDCount with localSsdEncryptionMode",
			input: Storage{
				EphemeralStorageLocalSsdConfig: &EphemeralStorageLocalSsdConfig{
					EphemeralCapacityGb: ptr[int64](500),
				},
				LocalSSDEncryptionMode: ptr("STANDARD_ENCRYPTION"),
			},
			wantValid: true,
		},
		{
			name: "valid: ephemeralStorageLocalSsdConfig with only enabled with localSsdEncryptionMode",
			input: Storage{
				EphemeralStorageLocalSsdConfig: &EphemeralStorageLocalSsdConfig{
					Enabled: ptr(true),
				},
				LocalSSDEncryptionMode: ptr("STANDARD_ENCRYPTION"),
			},
			wantValid: true,
		},
		{
			name: "valid: localNvmeSsdBlockConfig with localSsdEncryptionMode",
			input: Storage{
				LocalNvmeSsdBlockConfig: &LocalNvmeSsdBlockConfig{
					LocalSSDCount: ptr(2),
				},
				LocalSSDEncryptionMode: ptr("EPHEMERAL_KEY_ENCRYPTION"),
			},
			wantValid: true,
		},
		{
			name: "valid: localNvmeSsdBlockConfig without localSSDCount with localSsdEncryptionMode",
			input: Storage{
				LocalNvmeSsdBlockConfig: &LocalNvmeSsdBlockConfig{
					Enabled: ptr(true),
				},
				LocalSSDEncryptionMode: ptr("EPHEMERAL_KEY_ENCRYPTION"),
			},
			wantValid: true,
		},
		{
			name: "valid: ephemeralStorageLocalSsdConfig without localSsdEncryptionMode",
			input: Storage{
				EphemeralStorageLocalSsdConfig: &EphemeralStorageLocalSsdConfig{
					LocalSSDCount: ptr(2),
				},
			},
			wantValid: true,
		},
		{
			name: "valid: localNvmeSsdBlockConfig without localSsdEncryptionMode",
			input: Storage{
				LocalNvmeSsdBlockConfig: &LocalNvmeSsdBlockConfig{
					LocalSSDCount: ptr(2),
				},
			},
			wantValid: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isValid := true
			for _, program := range programs {
				out, _, err := program.Eval(map[string]interface{}{
					"self": mustConvertToMap(t, tc.input),
				})
				if err != nil {
					t.Fatalf("CEL evaluation failed: %v", err)
				}
				if out.Value() == false {
					isValid = false
					break
				}
			}

			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}
}

func TestStorageLocalSsdMutualExclusivityValidationRule(t *testing.T) {
	rules := getTypeValidationRules(t, "Storage", "at most one of localSSDCount, ephemeralStorageLocalSsdConfig, or localNvmeSsdBlockConfig")
	if len(rules) == 0 {
		t.Fatal("Expected validation rule for Local SSD mutual exclusivity in Storage struct")
	}
	var programs []cel.Program
	for _, rule := range rules {
		programs = append(programs, createCELProgram(t, rule))
	}

	tests := []struct {
		name      string
		input     Storage
		wantValid bool
	}{
		{
			name:      "valid: empty storage",
			input:     Storage{},
			wantValid: true,
		},
		{
			name: "valid: only localSSDCount specified",
			input: Storage{
				LocalSSDCount: ptr(2),
			},
			wantValid: true,
		},
		{
			name: "valid: only ephemeralStorageLocalSsdConfig specified",
			input: Storage{
				EphemeralStorageLocalSsdConfig: &EphemeralStorageLocalSsdConfig{
					LocalSSDCount:       ptr(2),
					EphemeralCapacityGb: ptr(int64(200)),
				},
			},
			wantValid: true,
		},
		{
			name: "valid: only ephemeralStorageLocalSsdConfig specified with omitted localSSDCount",
			input: Storage{
				EphemeralStorageLocalSsdConfig: &EphemeralStorageLocalSsdConfig{
					EphemeralCapacityGb: ptr[int64](500),
				},
			},
			wantValid: true,
		},
		{
			name: "valid: only localNvmeSsdBlockConfig specified",
			input: Storage{
				LocalNvmeSsdBlockConfig: &LocalNvmeSsdBlockConfig{
					LocalSSDCount: ptr(2),
				},
			},
			wantValid: true,
		},
		{
			name: "valid: only localNvmeSsdBlockConfig specified with omitted localSSDCount",
			input: Storage{
				LocalNvmeSsdBlockConfig: &LocalNvmeSsdBlockConfig{
					Enabled: ptr(true),
				},
			},
			wantValid: true,
		},
		{
			name: "valid: only ephemeralStorageLocalSsdConfig specified with only enabled",
			input: Storage{
				EphemeralStorageLocalSsdConfig: &EphemeralStorageLocalSsdConfig{
					Enabled: ptr(true),
				},
			},
			wantValid: true,
		},
		{
			name: "invalid: both localSSDCount and ephemeralStorageLocalSsdConfig specified",
			input: Storage{
				LocalSSDCount: ptr(2),
				EphemeralStorageLocalSsdConfig: &EphemeralStorageLocalSsdConfig{
					LocalSSDCount: ptr(2),
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: localSSDCount and ephemeralStorageLocalSsdConfig with omitted localSSDCount",
			input: Storage{
				LocalSSDCount: ptr(2),
				EphemeralStorageLocalSsdConfig: &EphemeralStorageLocalSsdConfig{
					EphemeralCapacityGb: ptr[int64](500),
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: both localSSDCount and localNvmeSsdBlockConfig specified",
			input: Storage{
				LocalSSDCount: ptr(2),
				LocalNvmeSsdBlockConfig: &LocalNvmeSsdBlockConfig{
					LocalSSDCount: ptr(2),
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: both ephemeralStorageLocalSsdConfig and localNvmeSsdBlockConfig specified",
			input: Storage{
				EphemeralStorageLocalSsdConfig: &EphemeralStorageLocalSsdConfig{
					LocalSSDCount: ptr(2),
				},
				LocalNvmeSsdBlockConfig: &LocalNvmeSsdBlockConfig{
					LocalSSDCount: ptr(2),
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: all three local SSD configurations specified",
			input: Storage{
				LocalSSDCount: ptr(2),
				EphemeralStorageLocalSsdConfig: &EphemeralStorageLocalSsdConfig{
					LocalSSDCount: ptr(2),
				},
				LocalNvmeSsdBlockConfig: &LocalNvmeSsdBlockConfig{
					LocalSSDCount: ptr(2),
				},
			},
			wantValid: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isValid := true
			for _, program := range programs {
				out, _, err := program.Eval(map[string]interface{}{
					"self": mustConvertToMap(t, tc.input),
				})
				if err != nil {
					t.Fatalf("CEL evaluation failed: %v", err)
				}
				if out.Value() == false {
					isValid = false
					break
				}
			}

			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}
}

func TestEphemeralStorageLocalSsdConfigEnabledValidationRule(t *testing.T) {
	rules := getTypeValidationRules(t, "EphemeralStorageLocalSsdConfig", "!has(self.enabled)")
	if len(rules) == 0 {
		t.Fatal("Expected validation rule for enabled in EphemeralStorageLocalSsdConfig struct")
	}
	var programs []cel.Program
	for _, rule := range rules {
		programs = append(programs, createCELProgram(t, rule))
	}

	tests := []struct {
		name      string
		input     EphemeralStorageLocalSsdConfig
		wantValid bool
	}{
		{
			name:      "valid: enabled omitted",
			input:     EphemeralStorageLocalSsdConfig{LocalSSDCount: ptr(2)},
			wantValid: true,
		},
		{
			name:      "valid: enabled omitted with only ephemeralCapacityGb",
			input:     EphemeralStorageLocalSsdConfig{EphemeralCapacityGb: ptr[int64](500)},
			wantValid: true,
		},
		{
			name:      "valid: enabled true",
			input:     EphemeralStorageLocalSsdConfig{Enabled: ptr(true)},
			wantValid: true,
		},
		{
			name: "valid: enabled true with only ephemeralCapacityGb",
			input: EphemeralStorageLocalSsdConfig{
				Enabled:             ptr(true),
				EphemeralCapacityGb: ptr[int64](500),
			},
			wantValid: true,
		},
		{
			name: "valid: enabled true with localSSDCount and ephemeralCapacityGb",
			input: EphemeralStorageLocalSsdConfig{
				Enabled:             ptr(true),
				LocalSSDCount:       ptr(4),
				EphemeralCapacityGb: ptr[int64](500),
			},
			wantValid: true,
		},
		{
			name:      "invalid: enabled false",
			input:     EphemeralStorageLocalSsdConfig{Enabled: ptr(false)},
			wantValid: false,
		},
		{
			name: "invalid: enabled false even with localSSDCount",
			input: EphemeralStorageLocalSsdConfig{
				Enabled:       ptr(false),
				LocalSSDCount: ptr(2),
			},
			wantValid: false,
		},
		{
			name: "invalid: enabled false with ephemeralCapacityGb",
			input: EphemeralStorageLocalSsdConfig{
				Enabled:             ptr(false),
				EphemeralCapacityGb: ptr[int64](500),
			},
			wantValid: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isValid := true
			for _, program := range programs {
				out, _, err := program.Eval(map[string]interface{}{
					"self": mustConvertToMap(t, tc.input),
				})
				if err != nil {
					t.Fatalf("CEL evaluation failed: %v", err)
				}
				if out.Value() == false {
					isValid = false
					break
				}
			}

			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}
}

func TestLocalNvmeSsdBlockConfigEnabledValidationRule(t *testing.T) {
	rules := getTypeValidationRules(t, "LocalNvmeSsdBlockConfig", "!has(self.enabled)")
	if len(rules) == 0 {
		t.Fatal("Expected validation rule for enabled in LocalNvmeSsdBlockConfig struct")
	}
	var programs []cel.Program
	for _, rule := range rules {
		programs = append(programs, createCELProgram(t, rule))
	}

	tests := []struct {
		name      string
		input     LocalNvmeSsdBlockConfig
		wantValid bool
	}{
		{
			name:      "valid: enabled omitted",
			input:     LocalNvmeSsdBlockConfig{LocalSSDCount: ptr(2)},
			wantValid: true,
		},
		{
			name:      "valid: enabled true",
			input:     LocalNvmeSsdBlockConfig{Enabled: ptr(true)},
			wantValid: true,
		},
		{
			name: "valid: enabled true with localSSDCount",
			input: LocalNvmeSsdBlockConfig{
				Enabled:       ptr(true),
				LocalSSDCount: ptr(4),
			},
			wantValid: true,
		},
		{
			name:      "invalid: enabled false",
			input:     LocalNvmeSsdBlockConfig{Enabled: ptr(false)},
			wantValid: false,
		},
		{
			name: "invalid: enabled false even with localSSDCount",
			input: LocalNvmeSsdBlockConfig{
				Enabled:       ptr(false),
				LocalSSDCount: ptr(2),
			},
			wantValid: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isValid := true
			for _, program := range programs {
				out, _, err := program.Eval(map[string]interface{}{
					"self": mustConvertToMap(t, tc.input),
				})
				if err != nil {
					t.Fatalf("CEL evaluation failed: %v", err)
				}
				if out.Value() == false {
					isValid = false
					break
				}
			}

			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}
}

func TestNetworkTagsAutopilotValidationRule(t *testing.T) {
	rules := getTypeValidationRules(t, "ComputeClassSpec", "nodePoolConfig.networkTags")
	var programs []cel.Program
	for _, rule := range rules {
		programs = append(programs, createCELProgram(t, rule))
	}

	tests := []struct {
		name      string
		input     ComputeClassSpec
		wantValid bool
	}{
		{
			name: "valid: networkTags with autopilot disabled",
			input: ComputeClassSpec{
				Autopilot: &Autopilot{
					Enabled: false,
				},
				NodePoolConfig: &NodePoolConfig{
					NetworkTags: []string{"secure-firewall", "allow-ssh"},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: networkTags without autopilot specified",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					NetworkTags: []string{"secure-firewall", "allow-ssh"},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: autopilot enabled without networkTags",
			input: ComputeClassSpec{
				Autopilot: &Autopilot{
					Enabled: true,
				},
				NodePoolConfig: &NodePoolConfig{},
			},
			wantValid: true,
		},
		{
			name: "valid: autopilot enabled with nil nodePoolConfig",
			input: ComputeClassSpec{
				Autopilot: &Autopilot{
					Enabled: true,
				},
			},
			wantValid: true,
		},
		{
			name: "valid: autopilot enabled with empty networkTags",
			input: ComputeClassSpec{
				Autopilot: &Autopilot{
					Enabled: true,
				},
				NodePoolConfig: &NodePoolConfig{
					NetworkTags: []string{},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: autopilot disabled with empty networkTags",
			input: ComputeClassSpec{
				Autopilot: &Autopilot{
					Enabled: false,
				},
				NodePoolConfig: &NodePoolConfig{
					NetworkTags: []string{},
				},
			},
			wantValid: true,
		},
		{
			name: "invalid: networkTags with autopilot enabled",
			input: ComputeClassSpec{
				Autopilot: &Autopilot{
					Enabled: true,
				},
				NodePoolConfig: &NodePoolConfig{
					NetworkTags: []string{"secure-firewall", "allow-ssh"},
				},
			},
			wantValid: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isValid := true
			for _, program := range programs {
				out, _, err := program.Eval(map[string]interface{}{
					"self": mustConvertToMap(t, tc.input),
				})
				if err != nil {
					t.Fatalf("CEL evaluation failed: %v", err)
				}
				if out.Value() == false {
					isValid = false
					break
				}
			}

			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}
}

func TestPriorityPerformanceMonitoringUnitValidationRule(t *testing.T) {
	rule := getFieldEnumValidationRule(t, "Priority", "performanceMonitoringUnit")
	program := createCELProgram(t, rule)

	tests := []struct {
		name      string
		input     Priority
		wantValid bool
	}{
		{
			name:      "valid: empty priority",
			input:     Priority{},
			wantValid: true,
		},
		{
			name: "valid: ARCHITECTURAL performanceMonitoringUnit",
			input: Priority{
				PerformanceMonitoringUnit: ptr("ARCHITECTURAL"),
			},
			wantValid: true,
		},
		{
			name: "valid: ENHANCED performanceMonitoringUnit",
			input: Priority{
				PerformanceMonitoringUnit: ptr("ENHANCED"),
			},
			wantValid: true,
		},
		{
			name: "valid: STANDARD performanceMonitoringUnit",
			input: Priority{
				PerformanceMonitoringUnit: ptr("STANDARD"),
			},
			wantValid: true,
		},
		{
			name: "invalid: inadmissible value INVALID_MODE",
			input: Priority{
				PerformanceMonitoringUnit: ptr("INVALID_MODE"),
			},
			wantValid: false,
		},
		{
			name: "invalid: inadmissible lowercase value architectural",
			input: Priority{
				PerformanceMonitoringUnit: ptr("architectural"),
			},
			wantValid: false,
		},
		{
			name: "invalid: inadmissible empty string value",
			input: Priority{
				PerformanceMonitoringUnit: ptr(""),
			},
			wantValid: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, _, err := program.Eval(map[string]interface{}{
				"self": mustConvertToMap(t, tc.input),
			})
			if err != nil {
				t.Fatalf("CEL evaluation failed: %v", err)
			}
			isValid := out.Value() == true
			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}
}

func TestOauthScopesAutopilotValidationRule(t *testing.T) {
	rules := getTypeValidationRules(t, "ComputeClassSpec", "oauthScopes cannot be used when Autopilot is enabled")
	if len(rules) == 0 {
		t.Fatalf("Could not find oauthScopes Autopilot validation rule in ComputeClassSpec")
	}

	var programs []cel.Program
	for _, rule := range rules {
		programs = append(programs, createCELProgram(t, rule))
	}

	tests := []struct {
		name      string
		input     ComputeClassSpec
		wantValid bool
	}{
		{
			name: "valid: oauthScopes with autopilot disabled",
			input: ComputeClassSpec{
				Autopilot: &Autopilot{
					Enabled: false,
				},
				NodePoolConfig: &NodePoolConfig{
					OAuthScopes: []string{"https://www.googleapis.com/auth/cloud-platform"},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: oauthScopes without autopilot specified",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					OAuthScopes: []string{"https://www.googleapis.com/auth/cloud-platform"},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: autopilot enabled without oauthScopes",
			input: ComputeClassSpec{
				Autopilot: &Autopilot{
					Enabled: true,
				},
				NodePoolConfig: &NodePoolConfig{},
			},
			wantValid: true,
		},
		{
			name: "valid: autopilot enabled with nil nodePoolConfig",
			input: ComputeClassSpec{
				Autopilot: &Autopilot{
					Enabled: true,
				},
			},
			wantValid: true,
		},
		{
			name: "valid: autopilot enabled with empty oauthScopes",
			input: ComputeClassSpec{
				Autopilot: &Autopilot{
					Enabled: true,
				},
				NodePoolConfig: &NodePoolConfig{
					OAuthScopes: []string{},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: autopilot disabled with empty oauthScopes",
			input: ComputeClassSpec{
				Autopilot: &Autopilot{
					Enabled: false,
				},
				NodePoolConfig: &NodePoolConfig{
					OAuthScopes: []string{},
				},
			},
			wantValid: true,
		},
		{
			name: "invalid: oauthScopes with autopilot enabled",
			input: ComputeClassSpec{
				Autopilot: &Autopilot{
					Enabled: true,
				},
				NodePoolConfig: &NodePoolConfig{
					OAuthScopes: []string{"https://www.googleapis.com/auth/cloud-platform"},
				},
			},
			wantValid: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isValid := true
			for _, program := range programs {
				out, _, err := program.Eval(map[string]interface{}{
					"self": mustConvertToMap(t, tc.input),
				})
				if err != nil {
					t.Fatalf("CEL evaluation failed: %v", err)
				}
				if out.Value() == false {
					isValid = false
					break
				}
			}

			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}
}

func TestResourceLabelsValidationRule(t *testing.T) {
	rules := getFieldValidationRules(t, "NodePoolConfig", "resourceLabels")
	var programs []cel.Program
	for _, rule := range rules {
		programs = append(programs, createCELProgram(t, rule))
	}

	tests := []struct {
		name      string
		input     NodePoolConfig
		wantValid bool
	}{
		{
			name:      "valid: empty NodePoolConfig",
			input:     NodePoolConfig{},
			wantValid: true,
		},
		{
			name: "valid: standard resource labels",
			input: NodePoolConfig{
				ResourceLabels: map[string]ResourceLabelValue{
					"billing": "marketing",
					"env":     "production",
				},
			},
			wantValid: true,
		},
		{
			name: "valid: key and value with numbers, underscores and hyphens",
			input: NodePoolConfig{
				ResourceLabels: map[string]ResourceLabelValue{
					"env-prod_1": "valid-val_1",
				},
			},
			wantValid: true,
		},
		{
			name: "valid: max size key (63 characters)",
			input: NodePoolConfig{
				ResourceLabels: map[string]ResourceLabelValue{
					"a" + strings.Repeat("b", 62): "value",
				},
			},
			wantValid: true,
		},
		{
			name: "valid: max size value (63 characters)",
			input: NodePoolConfig{
				ResourceLabels: map[string]ResourceLabelValue{
					"billing": ResourceLabelValue(strings.Repeat("a", 63)),
				},
			},
			wantValid: true,
		},
		{
			name: "valid: empty value",
			input: NodePoolConfig{
				ResourceLabels: map[string]ResourceLabelValue{
					"billing": "",
				},
			},
			wantValid: true,
		},
		{
			name: "invalid: key starting with number",
			input: NodePoolConfig{
				ResourceLabels: map[string]ResourceLabelValue{
					"1env": "prod",
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: key starting with hyphen",
			input: NodePoolConfig{
				ResourceLabels: map[string]ResourceLabelValue{
					"-env": "prod",
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: key starting with goog-",
			input: NodePoolConfig{
				ResourceLabels: map[string]ResourceLabelValue{
					"goog-reserved": "val",
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: key starting with gke-",
			input: NodePoolConfig{
				ResourceLabels: map[string]ResourceLabelValue{
					"gke-reserved": "val",
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: key with uppercase characters",
			input: NodePoolConfig{
				ResourceLabels: map[string]ResourceLabelValue{
					"Billing": "marketing",
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: oversized key (64 characters)",
			input: NodePoolConfig{
				ResourceLabels: map[string]ResourceLabelValue{
					"a" + strings.Repeat("b", 63): "value",
				},
			},
			wantValid: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isValid := evalFieldValidationRules(t, programs, tc.input, "resourceLabels")
			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}
}

func TestContainerdConfigValidationRules(t *testing.T) {
	rules := getTypeValidationRules(t, "ContainerdConfig", "registryHosts")
	var programs []cel.Program
	for _, rule := range rules {
		programs = append(programs, createCELProgram(t, rule))
	}

	tests := []struct {
		name      string
		input     ContainerdConfig
		wantValid bool
	}{
		{
			name: "valid: unique registry servers",
			input: ContainerdConfig{
				RegistryHosts: []*RegistryHostConfig{
					{
						Server: "server1.example.com",
						Hosts:  []*HostConfig{{Host: "mirror1.example.com"}},
					},
					{
						Server: "server2.example.com",
						Hosts:  []*HostConfig{{Host: "mirror2.example.com"}},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "invalid: duplicate registry servers",
			input: ContainerdConfig{
				RegistryHosts: []*RegistryHostConfig{
					{
						Server: "server.example.com",
						Hosts:  []*HostConfig{{Host: "mirror1.example.com"}},
					},
					{
						Server: "server.example.com",
						Hosts:  []*HostConfig{{Host: "mirror2.example.com"}},
					},
				},
			},
			wantValid: false,
		},
		{
			name:      "valid: empty containerd config",
			input:     ContainerdConfig{},
			wantValid: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isValid := true
			for _, program := range programs {
				out, _, err := program.Eval(map[string]interface{}{
					"self": mustConvertToMap(t, tc.input),
				})
				if err != nil {
					t.Fatalf("CEL evaluation failed: %v", err)
				}
				if out.Value() == false {
					isValid = false
					break
				}
			}

			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}
}

func TestPrivateRegistryAccessConfigValidationRules(t *testing.T) {
	rules := getTypeValidationRules(t, "PrivateRegistryAccessConfig", "")
	var programs []cel.Program
	for _, rule := range rules {
		programs = append(programs, createCELProgram(t, rule))
	}

	validGsmCert := &GCPSecretManagerCertificateConfig{
		SecretURI: ptr("projects/12345/secrets/my-ca-cert/versions/latest"),
	}

	tests := []struct {
		name      string
		input     PrivateRegistryAccessConfig
		wantValid bool
	}{
		{
			name: "valid: enabled with 1 CA config",
			input: PrivateRegistryAccessConfig{
				Enabled: ptr(true),
				CertificateAuthorityDomainConfig: []*CertificateAuthorityDomainConfig{
					{
						FQDNs:                             []string{"my.custom.domain"},
						GCPSecretManagerCertificateConfig: validGsmCert,
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: enabled with multiple CA configs with distinct FQDNs",
			input: PrivateRegistryAccessConfig{
				Enabled: ptr(true),
				CertificateAuthorityDomainConfig: []*CertificateAuthorityDomainConfig{
					{
						FQDNs:                             []string{"domain1.example.com"},
						GCPSecretManagerCertificateConfig: validGsmCert,
					},
					{
						FQDNs:                             []string{"domain2.example.com"},
						GCPSecretManagerCertificateConfig: validGsmCert,
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: disabled without CA configs",
			input: PrivateRegistryAccessConfig{
				Enabled: ptr(false),
			},
			wantValid: true,
		},
		{
			name:      "valid: empty config (disabled by default)",
			input:     PrivateRegistryAccessConfig{},
			wantValid: true,
		},
		{
			name: "invalid: disabled with CA configs",
			input: PrivateRegistryAccessConfig{
				Enabled: ptr(false),
				CertificateAuthorityDomainConfig: []*CertificateAuthorityDomainConfig{
					{
						FQDNs:                             []string{"my.custom.domain"},
						GCPSecretManagerCertificateConfig: validGsmCert,
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: enabled without CA configs",
			input: PrivateRegistryAccessConfig{
				Enabled: ptr(true),
			},
			wantValid: false,
		},
		{
			name: "invalid: enabled with empty CA configs list",
			input: PrivateRegistryAccessConfig{
				Enabled:                          ptr(true),
				CertificateAuthorityDomainConfig: []*CertificateAuthorityDomainConfig{},
			},
			wantValid: false,
		},
		{
			name: "invalid: enabled with more than 5 CA configs",
			input: PrivateRegistryAccessConfig{
				Enabled: ptr(true),
				CertificateAuthorityDomainConfig: []*CertificateAuthorityDomainConfig{
					{FQDNs: []string{"d1.com"}, GCPSecretManagerCertificateConfig: validGsmCert},
					{FQDNs: []string{"d2.com"}, GCPSecretManagerCertificateConfig: validGsmCert},
					{FQDNs: []string{"d3.com"}, GCPSecretManagerCertificateConfig: validGsmCert},
					{FQDNs: []string{"d4.com"}, GCPSecretManagerCertificateConfig: validGsmCert},
					{FQDNs: []string{"d5.com"}, GCPSecretManagerCertificateConfig: validGsmCert},
					{FQDNs: []string{"d6.com"}, GCPSecretManagerCertificateConfig: validGsmCert},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: repeated FQDN across CA configs",
			input: PrivateRegistryAccessConfig{
				Enabled: ptr(true),
				CertificateAuthorityDomainConfig: []*CertificateAuthorityDomainConfig{
					{
						FQDNs:                             []string{"shared.domain.com"},
						GCPSecretManagerCertificateConfig: validGsmCert,
					},
					{
						FQDNs:                             []string{"shared.domain.com"},
						GCPSecretManagerCertificateConfig: validGsmCert,
					},
				},
			},
			wantValid: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isValid := true
			for _, program := range programs {
				out, _, err := program.Eval(map[string]interface{}{
					"self": mustConvertToMap(t, tc.input),
				})
				if err != nil {
					t.Fatalf("CEL evaluation failed: %v", err)
				}
				if out.Value() == false {
					isValid = false
					break
				}
			}

			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}
}

func TestCertificateAuthorityDomainConfigValidationRules(t *testing.T) {
	rules := getTypeValidationRules(t, "CertificateAuthorityDomainConfig", "")
	var programs []cel.Program
	for _, rule := range rules {
		programs = append(programs, createCELProgram(t, rule))
	}

	validGsmCert := &GCPSecretManagerCertificateConfig{
		SecretURI: ptr("projects/12345/secrets/my-ca-cert/versions/latest"),
	}

	tests := []struct {
		name      string
		input     CertificateAuthorityDomainConfig
		wantValid bool
	}{
		{
			name: "valid: unique non-denylisted FQDNs",
			input: CertificateAuthorityDomainConfig{
				FQDNs: []string{
					"my.Custom-Domain.COM",
					"my.domain-ending-with-dot.com.",
					"my.domain-with-port.com:666",
					"10.5.7.8",
					"10.5.8.9:5000",
					"my.custom.domain",
				},
				GCPSecretManagerCertificateConfig: validGsmCert,
			},
			wantValid: true,
		},
		{
			name: "invalid: duplicate FQDN within one CA config",
			input: CertificateAuthorityDomainConfig{
				FQDNs: []string{
					"my.custom.domain.com",
					"my.custom.domain.com",
				},
				GCPSecretManagerCertificateConfig: validGsmCert,
			},
			wantValid: false,
		},
		{
			name: "invalid: denylisted suffix docker.io",
			input: CertificateAuthorityDomainConfig{
				FQDNs:                             []string{"registry.docker.io"},
				GCPSecretManagerCertificateConfig: validGsmCert,
			},
			wantValid: false,
		},
		{
			name: "invalid: denylisted suffix gcr.io",
			input: CertificateAuthorityDomainConfig{
				FQDNs:                             []string{"asia.gcr.io"},
				GCPSecretManagerCertificateConfig: validGsmCert,
			},
			wantValid: false,
		},
		{
			name: "invalid: denylisted suffix pkg.dev",
			input: CertificateAuthorityDomainConfig{
				FQDNs:                             []string{"us-central1-docker.pkg.dev"},
				GCPSecretManagerCertificateConfig: validGsmCert,
			},
			wantValid: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isValid := true
			for _, program := range programs {
				out, _, err := program.Eval(map[string]interface{}{
					"self": mustConvertToMap(t, tc.input),
				})
				if err != nil {
					t.Fatalf("CEL evaluation failed: %v", err)
				}
				if out.Value() == false {
					isValid = false
					break
				}
			}

			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}
}

func TestRegistryHostConfigValidationRules(t *testing.T) {
	rules := getTypeValidationRules(t, "RegistryHostConfig", "")
	var programs []cel.Program
	for _, rule := range rules {
		programs = append(programs, createCELProgram(t, rule))
	}

	validGsmCert := &RegistryHostCertificateConfig{
		GcpSecretManagerSecretUri: ptr("projects/12345/secrets/my-ca-cert/versions/latest"),
	}

	tests := []struct {
		name      string
		input     RegistryHostConfig
		wantValid bool
	}{
		{
			name: "valid: server and unique hosts",
			input: RegistryHostConfig{
				Server: "registry.example.com",
				Hosts: []*HostConfig{
					{Host: "mirror1.example.com"},
					{Host: "mirror2.example.com"},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: non-denylisted server with custom CA",
			input: RegistryHostConfig{
				Server: "10.0.0.1:5000",
				Hosts: []*HostConfig{
					{
						Host: "mirror1.example.com",
						CA:   []*RegistryHostCertificateConfig{validGsmCert},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "invalid: duplicate mirror hosts",
			input: RegistryHostConfig{
				Server: "registry.example.com",
				Hosts: []*HostConfig{
					{Host: "mirror.example.com"},
					{Host: "mirror.example.com"},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: denylisted server docker.io with custom CA",
			input: RegistryHostConfig{
				Server: "docker.io",
				Hosts: []*HostConfig{
					{
						Host: "mirror.example.com",
						CA:   []*RegistryHostCertificateConfig{validGsmCert},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: denylisted server gcr.io with custom CA",
			input: RegistryHostConfig{
				Server: "asia.gcr.io",
				Hosts: []*HostConfig{
					{
						Host: "mirror.example.com",
						CA:   []*RegistryHostCertificateConfig{validGsmCert},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: denylisted server pkg.dev with custom CA",
			input: RegistryHostConfig{
				Server: "us-central1-docker.pkg.dev",
				Hosts: []*HostConfig{
					{
						Host: "mirror.example.com",
						CA:   []*RegistryHostCertificateConfig{validGsmCert},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "valid: denylisted server without custom CA",
			input: RegistryHostConfig{
				Server: "docker.io",
				Hosts: []*HostConfig{
					{Host: "mirror.example.com"},
				},
			},
			wantValid: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isValid := true
			for _, program := range programs {
				out, _, err := program.Eval(map[string]interface{}{
					"self": mustConvertToMap(t, tc.input),
				})
				if err != nil {
					t.Fatalf("CEL evaluation failed: %v", err)
				}
				if out.Value() == false {
					isValid = false
					break
				}
			}

			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}
}

func TestNetworkConfigValidationRules(t *testing.T) {
	rules := getTypeValidationRules(t, "NetworkConfig", "")
	var programs []cel.Program
	for _, rule := range rules {
		programs = append(programs, createCELProgram(t, rule))
	}

	tests := []struct {
		name      string
		input     NetworkConfig
		wantValid bool
	}{
		{
			name: "valid: subnetPriorities with podRange",
			input: NetworkConfig{
				SubnetPriorities: []SubnetPriority{
					{
						Name:     "subnet-a",
						PodRange: "pod-range-a",
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: subnetPriorities without podRange",
			input: NetworkConfig{
				SubnetPriorities: []SubnetPriority{
					{Name: "subnet-a"},
					{Name: "subnet-b"},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: same subnet with different podRanges and omitted podRange",
			input: NetworkConfig{
				SubnetPriorities: []SubnetPriority{
					{Name: "subnet-a", PodRange: "pods-1"},
					{Name: "subnet-a", PodRange: "pods-2"},
					{Name: "subnet-a"},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: additionalNetworks with podRange",
			input: NetworkConfig{
				AdditionalNetworks: []AdditionalNetwork{
					{
						Name: "multinet-vpc-1",
						SubnetPriorities: []SubnetPriority{
							{
								Name:     "multinet-subnet-1",
								PodRange: "multinet-pods-1",
							},
						},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: additionalNetworks without podRange",
			input: NetworkConfig{
				AdditionalNetworks: []AdditionalNetwork{
					{
						Name: "rdma-vpc-2",
						SubnetPriorities: []SubnetPriority{
							{
								Name: "rdma-subnet-2",
							},
						},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: both subnetPriorities and additionalNetworks",
			input: NetworkConfig{
				SubnetPriorities: []SubnetPriority{
					{Name: "subnet-a"},
				},
				AdditionalNetworks: []AdditionalNetwork{
					{
						Name: "rdma-vpc-2",
						SubnetPriorities: []SubnetPriority{
							{Name: "rdma-subnet-2"},
						},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: additionalNetworks repeated on the same subnet without podRange",
			input: NetworkConfig{
				AdditionalNetworks: []AdditionalNetwork{
					{
						Name:             "rdma-vpc",
						SubnetPriorities: []SubnetPriority{{Name: "rdma-subnet"}},
					},
					{
						Name:             "rdma-vpc",
						SubnetPriorities: []SubnetPriority{{Name: "rdma-subnet"}},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: additionalNetworks repeated on the same subnet with the same podRange",
			input: NetworkConfig{
				AdditionalNetworks: []AdditionalNetwork{
					{
						Name:             "multinet-vpc",
						SubnetPriorities: []SubnetPriority{{Name: "multinet-subnet", PodRange: "multinet-pods"}},
					},
					{
						Name:             "multinet-vpc",
						SubnetPriorities: []SubnetPriority{{Name: "multinet-subnet", PodRange: "multinet-pods"}},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: additionalNetworks repeated on different subnets with different podRanges",
			input: NetworkConfig{
				AdditionalNetworks: []AdditionalNetwork{
					{
						Name:             "multinet-vpc",
						SubnetPriorities: []SubnetPriority{{Name: "multinet-subnet-1", PodRange: "multinet-pods-1"}},
					},
					{
						Name:             "multinet-vpc",
						SubnetPriorities: []SubnetPriority{{Name: "multinet-subnet-2", PodRange: "multinet-pods-2"}},
					},
					{
						Name:             "multinet-vpc",
						SubnetPriorities: []SubnetPriority{{Name: "multinet-subnet-3"}},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "invalid: additionalNetworks on the same subnet with different podRanges",
			input: NetworkConfig{
				AdditionalNetworks: []AdditionalNetwork{
					{
						Name:             "multinet-vpc",
						SubnetPriorities: []SubnetPriority{{Name: "multinet-subnet", PodRange: "multinet-pods-1"}},
					},
					{
						Name:             "multinet-vpc",
						SubnetPriorities: []SubnetPriority{{Name: "multinet-subnet", PodRange: "multinet-pods-2"}},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: additionalNetworks on the same subnet with podRange set on only one entry",
			input: NetworkConfig{
				AdditionalNetworks: []AdditionalNetwork{
					{
						Name:             "multinet-vpc",
						SubnetPriorities: []SubnetPriority{{Name: "multinet-subnet", PodRange: "multinet-pods"}},
					},
					{
						Name:             "multinet-vpc",
						SubnetPriorities: []SubnetPriority{{Name: "multinet-subnet"}},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: duplicate subnetPriorities with same podRange",
			input: NetworkConfig{
				SubnetPriorities: []SubnetPriority{
					{Name: "subnet-a", PodRange: "pods-1"},
					{Name: "subnet-a", PodRange: "pods-1"},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: duplicate subnetPriorities without podRange",
			input: NetworkConfig{
				SubnetPriorities: []SubnetPriority{
					{Name: "subnet-a"},
					{Name: "subnet-a"},
				},
			},
			wantValid: false,
		},
		{
			name:      "valid: empty networkConfig",
			input:     NetworkConfig{},
			wantValid: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isValid := true
			for _, program := range programs {
				out, _, err := program.Eval(map[string]interface{}{
					"self": mustConvertToMap(t, tc.input),
				})
				if err != nil {
					t.Fatalf("CEL evaluation failed: %v", err)
				}
				if out.Value() == false {
					isValid = false
					break
				}
			}

			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}
}

func TestAdditionalNetworksAcceleratorNetworkProfileValidationRule(t *testing.T) {
	rules := getTypeValidationRules(t, "ComputeClassSpec", "networkConfig.additionalNetworks")
	var programs []cel.Program
	for _, rule := range rules {
		programs = append(programs, createCELProgram(t, rule))
	}

	tests := []struct {
		name      string
		input     ComputeClassSpec
		wantValid bool
	}{
		{
			name: "valid: additionalNetworks without acceleratorNetworkProfile",
			input: ComputeClassSpec{
				NetworkConfig: &NetworkConfig{
					AdditionalNetworks: []AdditionalNetwork{
						{
							Name: "multinet-vpc-1",
							SubnetPriorities: []SubnetPriority{
								{Name: "multinet-subnet-1"},
							},
						},
					},
				},
				Priorities: []Priority{
					{MachineFamily: ptr("c3")},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: primary subnetPriorities with acceleratorNetworkProfile",
			input: ComputeClassSpec{
				NetworkConfig: &NetworkConfig{
					SubnetPriorities: []SubnetPriority{
						{
							Name:     "subnet-a",
							PodRange: "pod-range-a",
						},
					},
				},
				Priorities: []Priority{
					{
						AcceleratorNetworkProfile: ptr("auto-profile"),
						MachineFamily:             ptr("c3"),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "invalid: additionalNetworks with acceleratorNetworkProfile",
			input: ComputeClassSpec{
				NetworkConfig: &NetworkConfig{
					AdditionalNetworks: []AdditionalNetwork{
						{
							Name: "multinet-vpc-1",
							SubnetPriorities: []SubnetPriority{
								{Name: "multinet-subnet-1"},
							},
						},
					},
				},
				Priorities: []Priority{
					{
						AcceleratorNetworkProfile: ptr("auto-profile"),
						MachineFamily:             ptr("c3"),
					},
				},
			},
			wantValid: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isValid := true
			for _, program := range programs {
				out, _, err := program.Eval(map[string]interface{}{
					"self": mustConvertToMap(t, tc.input),
				})
				if err != nil {
					t.Fatalf("CEL evaluation failed: %v", err)
				}
				if out.Value() == false {
					isValid = false
					break
				}
			}

			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}
}

func TestContainerdConfigAutopilotValidationRule(t *testing.T) {
	rules := getTypeValidationRules(t, "ComputeClassSpec", "containerdConfig cannot be used when Autopilot is enabled")
	if len(rules) == 0 {
		t.Fatalf("Could not find containerdConfig Autopilot validation rule in ComputeClassSpec")
	}

	var programs []cel.Program
	for _, rule := range rules {
		programs = append(programs, createCELProgram(t, rule))
	}

	tests := []struct {
		name      string
		input     ComputeClassSpec
		wantValid bool
	}{
		{
			name: "valid: containerdConfig with autopilot disabled",
			input: ComputeClassSpec{
				Autopilot: &Autopilot{
					Enabled: false,
				},
				NodePoolConfig: &NodePoolConfig{
					ContainerdConfig: &ContainerdConfig{
						WritableCgroups: &WritableCgroups{
							Enabled: ptr(true),
						},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: containerdConfig without autopilot specified",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ContainerdConfig: &ContainerdConfig{
						WritableCgroups: &WritableCgroups{
							Enabled: ptr(true),
						},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: autopilot enabled without containerdConfig",
			input: ComputeClassSpec{
				Autopilot: &Autopilot{
					Enabled: true,
				},
				NodePoolConfig: &NodePoolConfig{},
			},
			wantValid: true,
		},
		{
			name: "valid: autopilot enabled with nil nodePoolConfig",
			input: ComputeClassSpec{
				Autopilot: &Autopilot{
					Enabled: true,
				},
			},
			wantValid: true,
		},
		{
			name: "invalid: containerdConfig with autopilot enabled",
			input: ComputeClassSpec{
				Autopilot: &Autopilot{
					Enabled: true,
				},
				NodePoolConfig: &NodePoolConfig{
					ContainerdConfig: &ContainerdConfig{
						WritableCgroups: &WritableCgroups{
							Enabled: ptr(true),
						},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: empty containerdConfig with autopilot enabled",
			input: ComputeClassSpec{
				Autopilot: &Autopilot{
					Enabled: true,
				},
				NodePoolConfig: &NodePoolConfig{
					ContainerdConfig: &ContainerdConfig{},
				},
			},
			wantValid: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isValid := true
			for _, program := range programs {
				out, _, err := program.Eval(map[string]interface{}{
					"self": mustConvertToMap(t, tc.input),
				})
				if err != nil {
					t.Fatalf("CEL evaluation failed: %v", err)
				}
				if out.Value() == false {
					isValid = false
					break
				}
			}

			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}
}

func TestPinnedGPUDriverVersionImageTypeValidationRule(t *testing.T) {
	rules := getTypeValidationRules(t, "ComputeClassSpec", "Pinned GPU driver versions are only supported with cos_containerd image type")
	var programs []cel.Program
	for _, rule := range rules {
		programs = append(programs, createCELProgram(t, rule))
	}

	tests := []struct {
		name      string
		input     ComputeClassSpec
		wantValid bool
	}{
		{
			name: "valid: pinned R-version with cos_containerd imageType",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ImageType: "cos_containerd",
				},
				Priorities: []Priority{
					{
						Gpu: &GPU{
							Type:          "nvidia-l4",
							Count:         1,
							DriverVersion: "R535",
						},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: pinned exact version with omitted nodePoolConfig",
			input: ComputeClassSpec{
				Priorities: []Priority{
					{
						Gpu: &GPU{
							Type:          "nvidia-l4",
							Count:         1,
							DriverVersion: "535.104.05",
						},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: pinned exact version with omitted imageType",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{},
				Priorities: []Priority{
					{
						Gpu: &GPU{
							Type:          "nvidia-l4",
							Count:         1,
							DriverVersion: "535.104.05",
						},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: legacy driver versions with ubuntu_containerd imageType",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ImageType: "ubuntu_containerd",
				},
				Priorities: []Priority{
					{
						Gpu: &GPU{
							Type:          "nvidia-l4",
							Count:         1,
							DriverVersion: "default",
						},
					},
					{
						Gpu: &GPU{
							Type:          "nvidia-l4",
							Count:         1,
							DriverVersion: "latest",
						},
					},
					{
						Gpu: &GPU{
							Type:          "nvidia-l4",
							Count:         1,
							DriverVersion: "autoinstall-disabled",
						},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "invalid: pinned R-version with ubuntu_containerd imageType",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ImageType: "ubuntu_containerd",
				},
				Priorities: []Priority{
					{
						Gpu: &GPU{
							Type:          "nvidia-l4",
							Count:         1,
							DriverVersion: "R535",
						},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: pinned exact version with custom_containerd imageType",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ImageType: "custom_containerd",
				},
				Priorities: []Priority{
					{
						Gpu: &GPU{
							Type:          "nvidia-l4",
							Count:         1,
							DriverVersion: "535.104.05",
						},
					},
				},
			},
			wantValid: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isValid := true
			for _, program := range programs {
				out, _, err := program.Eval(map[string]interface{}{
					"self": mustConvertToMap(t, tc.input),
				})
				if err != nil {
					t.Fatalf("CEL evaluation failed: %v", err)
				}
				if out.Value() == false {
					isValid = false
					break
				}
			}

			if isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}
}

func TestConfidentialGPULocationOrReservationValidationRule(t *testing.T) {
	rules := getTypeValidationRules(t, "ComputeClassSpec", "When using confidential GPUs")
	if len(rules) != 1 {
		t.Fatalf("Expected 1 validation rule, got %d", len(rules))
	}
	program := createCELProgram(t, rules[0])

	tests := []struct {
		name      string
		input     ComputeClassSpec
		wantValid bool
	}{
		{
			name: "valid: non-confidential GPU without location or reservation",
			input: ComputeClassSpec{
				Priorities: []Priority{
					{
						MachineType: ptr("g4-standard-48"),
						Gpu:         &GPU{Type: "nvidia-rtx-pro-6000", Count: 1},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: confidential non-GPU without location or reservation",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "SEV",
				},
				Priorities: []Priority{
					{
						MachineFamily: ptr("n2d"),
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: confidential GPU with priorityDefaults location zones",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "SEV",
				},
				PriorityDefaults: &PriorityDefaults{
					Location: &Location{
						Zones: []string{"us-central1-b"},
					},
				},
				Priorities: []Priority{
					{
						MachineType: ptr("g4-standard-48"),
						Gpu:         &GPU{Type: "nvidia-rtx-pro-6000", Count: 1},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: confidential GPU with per-priority location zones",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "SEV",
				},
				Priorities: []Priority{
					{
						MachineType: ptr("g4-standard-48"),
						Gpu:         &GPU{Type: "nvidia-rtx-pro-6000", Count: 1},
						Location: &Location{
							Zones: []string{"us-central1-b"},
						},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: confidential GPU with specific reservation and no location",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "SEV",
				},
				Priorities: []Priority{
					{
						MachineType: ptr("g4-standard-48"),
						Gpu:         &GPU{Type: "nvidia-rtx-pro-6000", Count: 1},
						Reservations: &Reservations{
							Affinity: SpecificAffinity,
							Specific: []SpecificReservation{
								{Name: "my-reservation"},
							},
						},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid: confidential GPU with mixed specific reservation and location zones priorities",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "SEV",
				},
				Priorities: []Priority{
					{
						MachineType: ptr("g4-standard-48"),
						Gpu:         &GPU{Type: "nvidia-rtx-pro-6000", Count: 1},
						Reservations: &Reservations{
							Affinity: SpecificAffinity,
							Specific: []SpecificReservation{
								{Name: "my-reservation"},
							},
						},
					},
					{
						MachineType: ptr("g4-standard-48"),
						Gpu:         &GPU{Type: "nvidia-rtx-pro-6000", Count: 1},
						Location: &Location{
							Zones: []string{"us-central1-b"},
						},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "invalid: confidential GPU without location or reservation",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "SEV",
				},
				Priorities: []Priority{
					{
						MachineType: ptr("g4-standard-48"),
						Gpu:         &GPU{Type: "nvidia-rtx-pro-6000", Count: 1},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: confidential GPU with location missing zones",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "SEV",
				},
				Priorities: []Priority{
					{
						MachineType: ptr("g4-standard-48"),
						Gpu:         &GPU{Type: "nvidia-rtx-pro-6000", Count: 1},
						Location:    &Location{},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: confidential GPU with AnyBestEffort reservation and no location",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "SEV",
				},
				Priorities: []Priority{
					{
						MachineType: ptr("g4-standard-48"),
						Gpu:         &GPU{Type: "nvidia-rtx-pro-6000", Count: 1},
						Reservations: &Reservations{
							Affinity: AnyBestEffortAffinity,
						},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: confidential GPU with None reservation and no location",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "SEV",
				},
				Priorities: []Priority{
					{
						MachineType: ptr("g4-standard-48"),
						Gpu:         &GPU{Type: "nvidia-rtx-pro-6000", Count: 1},
						Reservations: &Reservations{
							Affinity: NoneAffinity,
						},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: confidential GPU with AnyThenFail reservation and no location",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "SEV",
				},
				Priorities: []Priority{
					{
						MachineType: ptr("g4-standard-48"),
						Gpu:         &GPU{Type: "nvidia-rtx-pro-6000", Count: 1},
						Reservations: &Reservations{
							Affinity: AnyThenFail,
						},
					},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid: confidential GPU with second priority missing location and specific reservation",
			input: ComputeClassSpec{
				NodePoolConfig: &NodePoolConfig{
					ConfidentialNodeType: "SEV",
				},
				Priorities: []Priority{
					{
						MachineType: ptr("g4-standard-48"),
						Gpu:         &GPU{Type: "nvidia-rtx-pro-6000", Count: 1},
						Reservations: &Reservations{
							Affinity: SpecificAffinity,
							Specific: []SpecificReservation{
								{Name: "my-reservation"},
							},
						},
					},
					{
						MachineType: ptr("g4-standard-48"),
						Gpu:         &GPU{Type: "nvidia-rtx-pro-6000", Count: 1},
					},
				},
			},
			wantValid: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, _, err := program.Eval(map[string]interface{}{
				"self": mustConvertToMap(t, tc.input),
			})
			if err != nil {
				t.Fatalf("CEL evaluation failed: %v", err)
			}
			if isValid := out.Value() == true; isValid != tc.wantValid {
				t.Errorf("Validation result = %v, want %v", isValid, tc.wantValid)
			}
		})
	}
}
