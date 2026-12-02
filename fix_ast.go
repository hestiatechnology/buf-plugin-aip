package main

import (
	"bytes"
	"regexp"
	"slices"
	"sort"
	"strings"

	"buf.build/gen/go/bufbuild/protovalidate/protocolbuffers/go/buf/validate"
	"github.com/bufbuild/protocompile/ast"
	"github.com/bufbuild/protocompile/parser"
	"github.com/bufbuild/protocompile/reporter"
	"github.com/googleapis/api-linter/v2/lint"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
)

// Fixes that api-linter offers no usable suggestion for. They are made on the
// syntax tree, so positions are exact byte offsets.

// redundantIgnoreRule is not an AIP rule: buf's PROTOVALIDATE rule reports it.
const redundantIgnoreRule = "PROTOVALIDATE_REDUNDANT_IGNORE"

const (
	ruleResourceSingular = "AIP_0123_RESOURCE_SINGULAR"
	ruleResourcePlural   = "AIP_0123_RESOURCE_PLURAL"
	ruleOnlyLeading      = "AIP_0192_ONLY_LEADING_COMMENTS"
	ruleFieldBehavior    = "AIP_0203_FIELD_BEHAVIOR_REQUIRED"

	clientImport        = "google/api/client.proto"
	fieldBehaviorImport = "google/api/field_behavior.proto"
)

type edit struct {
	start, end int
	text       string
	order      int // keeps insertions at one offset in the order they were made
}

type astFile struct {
	src     []byte
	root    *ast.FileNode
	nodes   map[protoreflect.FullName]ast.Node
	edits   []edit
	imports map[string]bool
	applied int
}

func parseAST(path string, src []byte) (*astFile, error) {
	handler := reporter.NewHandler(nil)
	root, err := parser.Parse(path, bytes.NewReader(src), handler)
	if err != nil {
		return nil, err
	}
	f := &astFile{src: src, root: root, nodes: map[protoreflect.FullName]ast.Node{}, imports: map[string]bool{}}

	var pkg protoreflect.FullName
	for _, decl := range root.Decls {
		switch d := decl.(type) {
		case *ast.PackageNode:
			pkg = protoreflect.FullName(d.Name.AsIdentifier())
		case *ast.ImportNode:
			f.imports[d.Name.AsString()] = true
		}
	}
	qualify := func(scope protoreflect.FullName, name string) protoreflect.FullName {
		if scope == "" {
			return protoreflect.FullName(name)
		}

		return scope.Append(protoreflect.Name(name))
	}

	var walk func(scope protoreflect.FullName, node ast.Node)
	walk = func(scope protoreflect.FullName, node ast.Node) {
		switch n := node.(type) {
		case *ast.MessageNode:
			name := qualify(scope, n.Name.Val)
			f.nodes[name] = n
			for _, d := range n.Decls {
				walk(name, d)
			}
		case *ast.OneofNode:
			f.nodes[qualify(scope, n.Name.Val)] = n
			for _, d := range n.Decls {
				walk(scope, d)
			}
		case *ast.FieldNode:
			f.nodes[qualify(scope, n.Name.Val)] = n
		case *ast.MapFieldNode:
			f.nodes[qualify(scope, n.Name.Val)] = n
		case *ast.EnumNode:
			f.nodes[qualify(scope, n.Name.Val)] = n
			for _, d := range n.Decls {
				// Enum values are scoped to the enum's parent.
				if v, ok := d.(*ast.EnumValueNode); ok {
					f.nodes[qualify(scope, v.Name.Val)] = v
				}
			}
		case *ast.ServiceNode:
			name := qualify(scope, n.Name.Val)
			f.nodes[name] = n
			for _, d := range n.Decls {
				walk(name, d)
			}
		case *ast.RPCNode:
			f.nodes[qualify(scope, n.Name.Val)] = n
		}
	}
	for _, decl := range root.Decls {
		walk(pkg, decl)
	}

	return f, nil
}

func (f *astFile) start(n ast.Node) int { return f.root.NodeInfo(n).Start().Offset }

// end is the offset just past the node's last character.
func (f *astFile) end(n ast.Node) int {
	info := f.root.NodeInfo(n)

	return info.Start().Offset + len(info.RawText())
}

func (f *astFile) replace(start, end int, text string) {
	f.edits = append(f.edits, edit{start: start, end: end, text: text, order: len(f.edits)})
}

func (f *astFile) insert(at int, text string) { f.replace(at, at, text) }

// lineIndent returns the start of the line holding offset and its indentation.
func (f *astFile) lineIndent(offset int) (int, string) {
	lineStart := bytes.LastIndexByte(f.src[:offset], '\n') + 1
	i := lineStart
	for i < len(f.src) && (f.src[i] == ' ' || f.src[i] == '\t') {
		i++
	}

	return lineStart, string(f.src[lineStart:i])
}

func (f *astFile) hasComment(start, end int) bool {
	s := string(f.src[start:end])

	return strings.Contains(s, "//") || strings.Contains(s, "/*")
}

func (f *astFile) addImport(path string) {
	if f.imports[path] {
		return
	}
	f.imports[path] = true
	var after ast.Node
	for _, decl := range f.root.Decls {
		switch decl.(type) {
		case *ast.PackageNode, *ast.ImportNode:
			after = decl
		}
	}
	if after == nil {
		after = f.root.Syntax
		if f.root.Edition != nil {
			after = f.root.Edition
		}
	}
	// Past any trailing comment on that line.
	at := f.end(after)
	if i := bytes.IndexByte(f.src[at:], '\n'); i >= 0 {
		at += i
	}
	f.insert(at, "\nimport \""+path+"\";")
}

func (f *astFile) result() []byte {
	sort.Slice(f.edits, func(i, j int) bool {
		a, b := f.edits[i], f.edits[j]
		if a.start != b.start {
			return a.start < b.start
		}

		return a.order < b.order
	})
	var out []byte
	last := 0
	for _, e := range f.edits {
		if e.start < last {
			continue // overlapping
		}
		out = append(out, f.src[last:e.start]...)
		out = append(out, e.text...)
		last = e.end
	}

	return append(out, f.src[last:]...)
}

// --- redundant ignore ---

func optionName(o *ast.OptionNode) string {
	var parts []string
	for _, p := range o.Name.Parts {
		name := string(p.Name.AsIdentifier())
		if p.IsExtension() {
			name = "(" + strings.TrimPrefix(name, ".") + ")"
		}
		parts = append(parts, name)
	}

	return strings.Join(parts, ".")
}

func isZeroValueIgnore(v ast.ValueNode) bool {
	id, ok := v.Value().(ast.Identifier)

	return ok && id == "IGNORE_IF_ZERO_VALUE"
}

// removeElement deletes items[i] and its separator, if no comment would be lost.
func (f *astFile) removeElement(items []ast.Node, i int) bool {
	var start, end int
	if i < len(items)-1 {
		start, end = f.start(items[i]), f.start(items[i+1])
	} else {
		start, end = f.end(items[i-1]), f.end(items[i])
		// A separator belonging to the removed element.
		if end < len(f.src) && (f.src[end] == ',' || f.src[end] == ';') {
			end++
		}
	}
	if f.hasComment(start, end) {
		return false
	}
	f.replace(start, end, "")

	return true
}

// removeIgnore deletes `ignore: IGNORE_IF_ZERO_VALUE` from a field that tracks
// presence, where protovalidate treats it the same as leaving it out.
func (f *astFile) removeIgnore(field protoreflect.FieldDescriptor) {
	if !field.HasPresence() || field.IsList() || field.IsMap() {
		return
	}
	var compact *ast.CompactOptionsNode
	switch n := f.nodes[field.FullName()].(type) {
	case *ast.FieldNode:
		compact = n.Options
	}
	if compact == nil {
		return
	}
	options := make([]ast.Node, len(compact.Options))
	for i, o := range compact.Options {
		options[i] = o
	}
	dropOption := func(i int) {
		if len(options) > 1 {
			if f.removeElement(options, i) {
				f.applied++
			}

			return
		}
		// The only option: drop the brackets and the space before them.
		start := f.start(compact)
		for start > 0 && (f.src[start-1] == ' ' || f.src[start-1] == '\t' || f.src[start-1] == '\n') {
			start--
		}
		if !f.hasComment(start, f.end(compact)) {
			f.replace(start, f.end(compact), "")
			f.applied++
		}
	}

	for i, o := range compact.Options {
		switch optionName(o) {
		case "(buf.validate.field).ignore":
			if isZeroValueIgnore(o.Val) {
				dropOption(i)
			}
		case "(buf.validate.field)":
			literal, ok := o.Val.(*ast.MessageLiteralNode)
			if !ok {
				continue
			}
			elements := make([]ast.Node, len(literal.Elements))
			for j, e := range literal.Elements {
				elements[j] = e
			}
			for j, e := range literal.Elements {
				if e.Name.Value() != "ignore" || !isZeroValueIgnore(e.Val) {
					continue
				}
				if len(elements) == 1 {
					dropOption(i)
				} else if f.removeElement(elements, j) {
					f.applied++
				}
			}
		}
	}
}

// --- method signature ---

var wantedSignature = regexp.MustCompile("should include `\\(google\\.api\\.method_signature\\) = \"([^\"]*)\"`")

// missingSignature returns the signature to add, if the request has its fields.
func missingSignature(bufID string, prob lint.Problem) (string, bool) {
	if !strings.HasSuffix(bufID, "_METHOD_SIGNATURE") {
		return "", false
	}
	m := wantedSignature.FindStringSubmatch(prob.Message)
	method, ok := prob.Descriptor.(protoreflect.MethodDescriptor)
	if m == nil || !ok || len(signatureFields(method)) > 0 {
		return "", false
	}
	var fields []string
	if m[1] != "" {
		fields = strings.Split(m[1], ",")
	}

	return m[1], hasFieldPaths(method.Input(), fields)
}

func (f *astFile) addSignature(method protoreflect.FullName, signature string) {
	rpc, ok := f.nodes[method].(*ast.RPCNode)
	if !ok {
		return
	}
	_, indent := f.lineIndent(f.start(rpc))
	option := indent + "  option (google.api.method_signature) = \"" + signature + "\";\n"
	if rpc.OpenBrace == nil {
		semi := f.start(rpc.Semicolon)
		f.replace(semi, semi+1, " {\n"+option+indent+"}")
	} else {
		brace := f.start(rpc.CloseBrace)
		lineStart, _ := f.lineIndent(brace)
		if strings.TrimSpace(string(f.src[lineStart:brace])) == "" {
			f.insert(lineStart, option)
		} else {
			f.insert(brace, "\n"+option+indent)
		}
	}
	f.addImport(clientImport)
	f.applied++
}

// --- resource singular / plural ---

var (
	quotedValue    = regexp.MustCompile(`"([^"]*)"`)
	mangledAcronym = regexp.MustCompile(`^[a-z][A-Z]`)
)

// resourceName returns which google.api.resource key to set, and to what.
func resourceName(bufID string, prob lint.Problem) (key, value string, ok bool) {
	// A message declaring another resource's type (BlueprintComment typed as
	// Blueprint) is a bug to fix by hand, not to spell out in more annotations.
	if message, isMessage := prob.Descriptor.(protoreflect.MessageDescriptor); !isMessage || !typeMatchesMessage(message) {
		return "", "", false
	}
	switch bufID {
	case ruleResourceSingular:
		key = "singular"
	case ruleResourcePlural:
		key = "plural"
	default:
		return "", "", false
	}
	if m := quotedValue.FindStringSubmatch(prob.Message); m != nil {
		// The rule lower-cases only the first letter, turning DPP into "dPP".
		return key, m[1], m[1] != "" && !mangledAcronym.MatchString(m[1])
	}

	// The message does not say what the value should be.
	return "", "", false
}

func typeMatchesMessage(message protoreflect.MessageDescriptor) bool {
	// Compiled options hold dynamic extension values: re-read them.
	raw, err := proto.Marshal(message.Options())
	if err != nil {
		return false
	}
	options := &descriptorpb.MessageOptions{}
	if err := proto.Unmarshal(raw, options); err != nil {
		return false
	}
	r, ok := proto.GetExtension(options, annotations.E_Resource).(*annotations.ResourceDescriptor)
	if !ok {
		return false
	}
	_, kind, found := strings.Cut(r.GetType(), "/")

	return found && strings.EqualFold(kind, string(message.Name()))
}

func (f *astFile) setResourceName(message protoreflect.FullName, key, value string) {
	node, ok := f.nodes[message].(*ast.MessageNode)
	if !ok {
		return
	}
	for _, decl := range node.Decls {
		o, ok := decl.(*ast.OptionNode)
		if !ok || optionName(o) != "(google.api.resource)" {
			continue
		}
		literal, ok := o.Val.(*ast.MessageLiteralNode)
		if !ok || len(literal.Elements) == 0 {
			return
		}
		for _, e := range literal.Elements {
			if e.Name.Value() == key {
				f.replace(f.start(e.Val), f.end(e.Val), "\""+value+"\"")
				f.applied++

				return
			}
		}
		last := literal.Elements[len(literal.Elements)-1]
		at := f.end(last)
		sep := ""
		if at < len(f.src) && (f.src[at] == ',' || f.src[at] == ';') {
			sep = string(f.src[at])
			at++
		} else if len(literal.Seps) > 0 && literal.Seps[0] != nil {
			sep = string(literal.Seps[0].Rune)
		}
		_, indent := f.lineIndent(f.start(last))
		entry := key + ": \"" + value + "\""
		multiline := f.root.NodeInfo(literal).Start().Line != f.root.NodeInfo(literal).End().Line
		prefix := ""
		if sep != "" && f.src[at-1] != sep[0] {
			prefix = sep
		}
		if multiline {
			f.insert(at, prefix+"\n"+indent+entry)
		} else {
			f.insert(at, prefix+" "+entry)
		}
		f.applied++

		return
	}
}

// --- comments ---

// moveComment turns a trailing comment into a leading one, and closes the gap
// between a comment and the element it documents.
func (f *astFile) moveComment(element protoreflect.FullName) {
	node, ok := f.nodes[element]
	if !ok {
		return
	}
	info := f.root.NodeInfo(node)
	lineStart, indent := f.lineIndent(f.start(node))

	if trailing := info.TrailingComments(); trailing.Len() > 0 {
		var text strings.Builder
		for i := range trailing.Len() {
			raw := trailing.Index(i).RawText()
			if !strings.HasPrefix(raw, "//") {
				return
			}
			text.WriteString(indent + strings.TrimRight(raw, "\n") + "\n")
		}
		for i := range trailing.Len() {
			c := trailing.Index(i)
			start := c.Start().Offset
			end := start + len(strings.TrimRight(c.RawText(), "\n"))
			for start > 0 && (f.src[start-1] == ' ' || f.src[start-1] == '\t') {
				start--
			}
			// A comment on its own line takes the line with it.
			if start > 0 && f.src[start-1] == '\n' && end < len(f.src) && f.src[end] == '\n' {
				end++
			}
			f.replace(start, end, "")
		}
		f.insert(lineStart, text.String())
		f.applied++

		return
	}

	if leading := info.LeadingComments(); leading.Len() > 0 {
		last := leading.Index(leading.Len() - 1)
		end := last.Start().Offset + len(strings.TrimRight(last.RawText(), "\n"))
		if end < lineStart-1 && strings.TrimSpace(string(f.src[end:lineStart])) == "" {
			f.replace(end, lineStart, "\n")
			f.applied++
		}
	}
}

// --- field_behavior ---

// derivedRequired reports whether protovalidate already marks the field
// required, which makes REQUIRED the only consistent field_behavior.
func derivedRequired(bufID string, prob lint.Problem) bool {
	field, ok := prob.Descriptor.(protoreflect.FieldDescriptor)
	if bufID != ruleFieldBehavior || !ok {
		return false
	}
	var behaviors, required bool
	field.Options().ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch fd.FullName() {
		case "google.api.field_behavior":
			behaviors = true
		case "buf.validate.field":
			if rules, err := asFieldRules(v.Message().Interface()); err == nil {
				required = rules.GetRequired()
			}
		}

		return true
	})

	return required && !behaviors
}

func asFieldRules(m proto.Message) (*validate.FieldRules, error) {
	b, err := proto.Marshal(m)
	if err != nil {
		return nil, err
	}
	rules := &validate.FieldRules{}

	return rules, proto.Unmarshal(b, rules)
}

func (f *astFile) addRequired(field protoreflect.FullName) {
	node, ok := f.nodes[field].(*ast.FieldNode)
	if !ok {
		return
	}
	const option = "(google.api.field_behavior) = REQUIRED"
	switch {
	case node.Options == nil:
		f.insert(f.start(node.Semicolon), " ["+option+"]")
	case len(node.Options.Options) > 0:
		last := node.Options.Options[len(node.Options.Options)-1]
		if f.root.NodeInfo(node.Options).Start().Line == f.root.NodeInfo(node.Options).End().Line {
			f.insert(f.end(last), ", "+option)
		} else {
			_, indent := f.lineIndent(f.start(last))
			f.insert(f.end(last), ",\n"+indent+option)
		}
	default:
		return
	}
	f.addImport(fieldBehaviorImport)
	f.applied++
}

// --- driver ---

func extraFixable(bufID string, prob lint.Problem) bool {
	if _, ok := missingSignature(bufID, prob); ok {
		return true
	}
	if _, _, ok := resourceName(bufID, prob); ok {
		return true
	}

	return bufID == ruleOnlyLeading || derivedRequired(bufID, prob)
}

func wantsRedundantIgnore(opts FixOptions) bool {
	match := func(s string) bool { return strings.EqualFold(s, redundantIgnoreRule) }
	if slices.ContainsFunc(opts.Except, match) || len(opts.Categories) > 0 {
		return false
	}

	return len(opts.Rules) == 0 || slices.ContainsFunc(opts.Rules, match)
}

// astFixes returns the rewritten content and number of fixes for one file.
func astFixes(path string, src []byte, fd protoreflect.FileDescriptor, problems []lint.Problem, opts FixOptions) ([]byte, int, error) {
	f, err := parseAST(path, src)
	if err != nil {
		return nil, 0, err
	}

	if wantsRedundantIgnore(opts) {
		var walk func(protoreflect.MessageDescriptors)
		walk = func(messages protoreflect.MessageDescriptors) {
			for i := range messages.Len() {
				m := messages.Get(i)
				for j := range m.Fields().Len() {
					field := m.Fields().Get(j)
					if hasZeroValueIgnore(field) {
						f.removeIgnore(field)
					}
				}
				walk(m.Messages())
			}
		}
		walk(fd.Messages())
	}

	for _, prob := range problems {
		bufID := ruleNameToBufRuleID(prob.RuleID)
		if !matchesFilter(bufID, prob.RuleID, opts) || prob.Descriptor == nil {
			continue
		}
		name := prob.Descriptor.FullName()
		if signature, ok := missingSignature(bufID, prob); ok {
			f.addSignature(name, signature)
		} else if key, value, ok := resourceName(bufID, prob); ok {
			f.setResourceName(name, key, value)
		} else if bufID == ruleOnlyLeading {
			f.moveComment(name)
		} else if derivedRequired(bufID, prob) {
			f.addRequired(name)
		}
	}

	return f.result(), f.applied, nil
}

func hasZeroValueIgnore(field protoreflect.FieldDescriptor) bool {
	found := false
	field.Options().ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if fd.FullName() == "buf.validate.field" {
			if rules, err := asFieldRules(v.Message().Interface()); err == nil {
				found = rules.GetIgnore() == validate.Ignore_IGNORE_IF_ZERO_VALUE
			}
		}

		return true
	})

	return found
}
