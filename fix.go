package main

import (
	"bytes"
	"context"
	"embed"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"buf.build/gen/go/bufbuild/protovalidate/protocolbuffers/go/buf/validate"
	"github.com/bufbuild/protocompile"
	"github.com/bufbuild/protocompile/wellknownimports"
	"github.com/googleapis/api-linter/v2/lint"
	"github.com/googleapis/api-linter/v2/rules"
	"github.com/pmezard/go-difflib/difflib"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
)

//go:embed proto_deps
var embeddedProtoDeps embed.FS

type embeddedResolver struct {
	fallback protocompile.Resolver
}

func (r *embeddedResolver) FindFileByPath(path string) (protocompile.SearchResult, error) {
	cleanPath := filepath.ToSlash(filepath.Clean(path))
	data, err := embeddedProtoDeps.ReadFile("proto_deps/" + cleanPath)
	if err == nil {
		return protocompile.SearchResult{Source: bytes.NewReader(data)}, nil
	}
	if r.fallback != nil {
		return r.fallback.FindFileByPath(path)
	}
	return protocompile.SearchResult{}, os.ErrNotExist
}

type textReplacement struct {
	startLine int
	startCol  int
	endLine   int
	endCol    int
	newText   string
	ruleID    string
	message   string
}

// FixOptions configures the fix runner.
type FixOptions struct {
	DryRun      bool
	Diff        bool
	ImportPaths []string
	Rules       []string
	Categories  []string
	Except      []string
}

// FixResult records changes made to a file.
type FixResult struct {
	FilePath string
	Diff     string
	Fixed    int
}

func runFix(args []string) {
	fs := flag.NewFlagSet("fix", flag.ExitOnError)
	dryRun := fs.Bool("dry-run", false, "Print changes without modifying files on disk")
	diff := fs.Bool("diff", false, "Print unified diffs of suggested fixes")
	var importPaths stringListFlag
	fs.Var(&importPaths, "I", "Import directories to search for dependencies")
	var ruleFilter stringListFlag
	fs.Var(&ruleFilter, "rule", "Apply only specific rule(s), e.g. AIP_0142_TIME_FIELD_NAMES")
	var categoryFilter stringListFlag
	fs.Var(&categoryFilter, "category", "Apply only rules in category, e.g. AIP_0142, AIP_CORE")
	var exceptFilter stringListFlag
	fs.Var(&exceptFilter, "except", "Exclude specific rule(s) or category, e.g. AIP_0122_NAME_SUFFIX")

	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: buf-plugin-aip fix [flags] [paths...]\n\n")
		fmt.Fprintf(os.Stderr, "Fixes AIP violations that can be resolved without changing the API contract\n(signatures, annotations, comment placement, redundant options). Others need\na manual change.\n\nFlags:\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		os.Exit(1)
	}

	targets := fs.Args()
	if len(targets) == 0 {
		targets = []string{"."}
	}

	results, err := FixFiles(context.Background(), targets, FixOptions{
		DryRun:      *dryRun,
		Diff:        *diff,
		ImportPaths: importPaths,
		Rules:       ruleFilter,
		Categories:  categoryFilter,
		Except:      exceptFilter,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	totalFixed := 0
	for _, res := range results {
		totalFixed += res.Fixed
		if res.Fixed > 0 {
			if *dryRun {
				fmt.Printf("[dry-run] %s: %d fixes available\n", res.FilePath, res.Fixed)
			} else {
				fmt.Printf("[fixed]   %s: applied %d fixes\n", res.FilePath, res.Fixed)
			}
			if *diff && res.Diff != "" {
				fmt.Print(res.Diff)
			}
		}
	}

	if totalFixed == 0 {
		fmt.Println("No auto-fixable AIP violations found.")
	} else {
		action := "applied"
		if *dryRun {
			action = "found"
		}
		fmt.Printf("\nDone: %d total fixes %s across %d files.\n", totalFixed, action, len(results))
	}
}

type stringListFlag []string

func (s *stringListFlag) String() string {
	return strings.Join(*s, ", ")
}

func (s *stringListFlag) Set(val string) error {
	// Support comma-separated values as well
	parts := strings.Split(val, ",")
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			*s = append(*s, trimmed)
		}
	}
	return nil
}

// FixFiles applies the auto-fixes that cannot change the API contract.
//
// api-linter suggestions are editor hints that replace a single span of text.
// Renaming a field, message or type that way leaves references (RPC signatures,
// HTTP path templates, CEL expressions, other files) pointing at the old name,
// and changes the wire/JSON contract. Those are never applied. Everything is
// done in memory, and nothing is written unless the edited files compile to the
// same descriptors, ignoring the options a safe fix is allowed to touch.
func FixFiles(ctx context.Context, paths []string, opts FixOptions) ([]FixResult, error) {
	if err := validateCategories(opts.Categories); err != nil {
		return nil, err
	}
	protoFiles, importDirs, err := discoverProtoFiles(paths, opts.ImportPaths)
	if err != nil {
		return nil, err
	}
	if len(protoFiles) == 0 {
		return nil, nil
	}

	relativeFiles := make([]string, len(protoFiles))
	fileToAbs := make(map[string]string, len(protoFiles))
	original := make(map[string][]byte, len(protoFiles))
	for i, pf := range protoFiles {
		rel := pf
		for _, dir := range importDirs {
			if r, err := filepath.Rel(dir, pf); err == nil && !strings.HasPrefix(r, "..") {
				rel = filepath.ToSlash(r)
				break
			}
		}
		relativeFiles[i] = rel
		fileToAbs[rel] = pf
		if original[pf], err = os.ReadFile(pf); err != nil {
			return nil, err
		}
	}

	before, err := compileFiles(ctx, relativeFiles, importDirs, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to compile proto files: %w", err)
	}

	registry := lint.NewRuleRegistry()
	if err := rules.Add(registry); err != nil {
		return nil, err
	}
	responses, err := lint.New(registry, lint.Configs{{EnabledRules: []string{"all"}}}).LintProtos(before...)
	if err != nil {
		return nil, err
	}

	replacements := make(map[string][]textReplacement)
	for _, resp := range responses {
		for _, prob := range resp.Problems {
			bufID := ruleNameToBufRuleID(prob.RuleID)
			if !matchesFilter(bufID, prob.RuleID, opts) || !canFix(bufID, prob) {
				continue
			}
			span := prob.Location.Span
			r := textReplacement{
				startLine: int(span[0]),
				startCol:  int(span[1]),
				newText:   prob.Suggestion,
				ruleID:    bufID,
				message:   prob.Message,
			}
			if len(span) == 4 {
				r.endLine, r.endCol = int(span[2]), int(span[3])
			} else {
				r.endLine, r.endCol = int(span[0]), int(span[2])
			}
			if abs, ok := fileToAbs[resp.FilePath]; ok {
				replacements[abs] = append(replacements[abs], r)
			}
		}
	}

	// Stage 1: apply api-linter suggestions. Stage 2: syntax tree fixes, against
	// the result of stage 1.
	edited := make(map[string][]byte)
	fixed := make(map[string]int)
	for filePath, reps := range replacements {
		content, applied := applyReplacements(original[filePath], reps)
		if applied > 0 && !bytes.Equal(content, original[filePath]) {
			edited[filePath], fixed[filePath] = content, applied
		}
	}

	middle, err := compileFiles(ctx, relativeFiles, importDirs, overlay(fileToAbs, edited))
	if err != nil {
		return nil, fmt.Errorf("fixes would break compilation, nothing was written: %w", err)
	}
	responses, err = lint.New(registry, lint.Configs{{EnabledRules: []string{"all"}}}).LintProtos(middle...)
	if err != nil {
		return nil, err
	}
	problems := make(map[string][]lint.Problem)
	for _, resp := range responses {
		problems[resp.FilePath] = append(problems[resp.FilePath], resp.Problems...)
	}
	for _, fd := range middle {
		filePath, ok := fileToAbs[fd.Path()]
		if !ok {
			continue
		}
		src, ok := edited[filePath]
		if !ok {
			src = original[filePath]
		}
		content, applied, err := astFixes(fd.Path(), src, fd, problems[fd.Path()], opts)
		if err != nil {
			return nil, err
		}
		if applied > 0 {
			edited[filePath] = content
			fixed[filePath] += applied
		}
	}
	if len(edited) == 0 {
		return nil, nil
	}

	after, err := compileFiles(ctx, relativeFiles, importDirs, overlay(fileToAbs, edited))
	if err != nil {
		return nil, fmt.Errorf("fixes would break compilation, nothing was written: %w", err)
	}
	for i := range before {
		// An untouched file cannot have changed, and large custom options do not
		// serialize identically from one compile to the next.
		if _, ok := edited[fileToAbs[before[i].Path()]]; !ok {
			continue
		}
		same, err := sameContract(before[i], after[i])
		if err != nil {
			return nil, err
		}
		if !same {
			return nil, fmt.Errorf("fixes would change the contract of %s, nothing was written", before[i].Path())
		}
	}

	var results []FixResult
	for filePath, content := range edited {
		diffText, err := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{
			A:        difflib.SplitLines(string(original[filePath])),
			B:        difflib.SplitLines(string(content)),
			FromFile: "a/" + filepath.Base(filePath),
			ToFile:   "b/" + filepath.Base(filePath),
			Context:  3,
		})
		if err != nil {
			return nil, err
		}
		results = append(results, FixResult{FilePath: filePath, Fixed: fixed[filePath], Diff: diffText})
	}
	sort.Slice(results, func(i, j int) bool {
		return results[i].FilePath < results[j].FilePath
	})
	if !opts.DryRun {
		for _, res := range results {
			if err := os.WriteFile(res.FilePath, edited[res.FilePath], 0644); err != nil {
				return nil, err
			}
		}
	}

	return results, nil
}

// overlay keys edited contents by import path.
func overlay(fileToAbs map[string]string, edited map[string][]byte) map[string][]byte {
	out := make(map[string][]byte, len(edited))
	for rel, abs := range fileToAbs {
		if content, ok := edited[abs]; ok {
			out[rel] = content
		}
	}

	return out
}

// compileFiles compiles the given files, reading any file present in overlay
// from memory instead of disk.
func compileFiles(ctx context.Context, files, importDirs []string, overlay map[string][]byte) ([]protoreflect.FileDescriptor, error) {
	compiler := protocompile.Compiler{
		Resolver: wellknownimports.WithStandardImports(
			&embeddedResolver{
				fallback: &protocompile.SourceResolver{
					ImportPaths: importDirs,
					Accessor: func(path string) (io.ReadCloser, error) {
						if data, ok := overlay[path]; ok {
							return io.NopCloser(bytes.NewReader(data)), nil
						}
						return os.Open(path)
					},
				},
			},
		),
		SourceInfoMode: protocompile.SourceInfoExtraOptionLocations,
	}
	compiled, err := compiler.Compile(ctx, files...)
	if err != nil {
		return nil, err
	}
	descriptors := make([]protoreflect.FileDescriptor, len(compiled))
	for i, f := range compiled {
		descriptors[i] = f
	}

	return descriptors, nil
}

var languageOptionRules = map[string]bool{
	"AIP_0191_CSHARP_NAMESPACE": true,
	"AIP_0191_JAVA_PACKAGE":     true,
	"AIP_0191_PHP_NAMESPACE":    true,
	"AIP_0191_RUBY_PACKAGE":     true,
}

// isSafeFixRule reports whether a rule's suggestion only touches client library
// metadata, never names, types or the wire format.
func isSafeFixRule(ruleID string) bool {
	switch ruleID {
	case ruleResourceSingular, ruleResourcePlural, ruleOnlyLeading, ruleFieldBehavior:
		return true
	}

	return languageOptionRules[ruleID] || strings.HasSuffix(ruleID, "_METHOD_SIGNATURE")
}

var quoted = regexp.MustCompile(`"([^"]*)"`)

// canFix reports whether this particular problem can be fixed automatically.
func canFix(bufID string, prob lint.Problem) bool {
	if !(languageOptionRules[bufID] || strings.HasSuffix(bufID, "_METHOD_SIGNATURE")) || prob.Suggestion == "" || prob.Location == nil || len(prob.Location.Span) < 3 {
		return false
	}
	if languageOptionRules[bufID] {
		return true
	}
	// The compiler does not check method signatures, and the rules suggest the
	// AIP-ideal one even when the request has no such fields.
	method, ok := prob.Descriptor.(protoreflect.MethodDescriptor)
	if !ok {
		return false
	}
	m := quoted.FindStringSubmatch(prob.Suggestion)
	if m == nil {
		return false
	}

	var suggested []string
	if m[1] != "" {
		suggested = strings.Split(m[1], ",")
	}
	if !hasFieldPaths(method.Input(), suggested) {
		return false
	}

	// Never drop a parameter the current signature validly names. With a
	// partial request message the rules suggest a shorter signature.
	for _, field := range signatureFields(method) {
		if hasFieldPaths(method.Input(), []string{field}) && !slices.Contains(suggested, field) {
			return false
		}
	}

	return true
}

// signatureFields returns the field paths named by the method's signatures.
func signatureFields(method protoreflect.MethodDescriptor) []string {
	var fields []string
	method.Options().ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if fd.FullName() == "google.api.method_signature" {
			for i := range v.List().Len() {
				for _, field := range strings.Split(v.List().Get(i).String(), ",") {
					fields = append(fields, strings.TrimSpace(field))
				}
			}
		}

		return true
	})

	return fields
}

func hasFieldPaths(msg protoreflect.MessageDescriptor, paths []string) bool {
	for _, path := range paths {
		current := msg
		for _, part := range strings.Split(path, ".") {
			if current == nil {
				return false
			}
			field := current.Fields().ByName(protoreflect.Name(part))
			if field == nil {
				return false
			}
			current = field.Message()
		}
	}

	return true
}

// sameContract reports whether b differs from a only in the ways a safe fix is
// allowed to: method signatures, language package options, resource
// singular/plural, imports of annotation files, a redundant protovalidate
// ignore, and field_behavior = REQUIRED on fields protovalidate already requires.
// Comments live in source info, which is not compared.
func sameContract(a, b protoreflect.FileDescriptor) (bool, error) {
	load := func(f protoreflect.FileDescriptor) (*descriptorpb.FileDescriptorProto, error) {
		raw, err := proto.Marshal(protodesc.ToFileDescriptorProto(f))
		if err != nil {
			return nil, err
		}
		// Re-read so that options use the linked-in Go extension types.
		out := &descriptorpb.FileDescriptorProto{}

		return out, proto.Unmarshal(raw, out)
	}
	before, err := load(a)
	if err != nil {
		return false, err
	}
	after, err := load(b)
	if err != nil {
		return false, err
	}

	// Added annotation imports are fine; anything removed or reordered is not.
	var imports []string
	for _, dep := range after.Dependency {
		added := !slices.Contains(before.Dependency, dep)
		if !added || (dep != clientImport && dep != fieldBehaviorImport) {
			imports = append(imports, dep)
		}
	}
	if !slices.Equal(before.Dependency, imports) {
		return false, nil
	}

	allowRequired(before.MessageType, after.MessageType)
	for _, fdp := range []*descriptorpb.FileDescriptorProto{before, after} {
		fdp.SourceCodeInfo = nil
		fdp.Dependency, fdp.PublicDependency, fdp.WeakDependency = nil, nil, nil
		if o := fdp.Options; o != nil {
			o.JavaPackage, o.CsharpNamespace, o.PhpNamespace, o.RubyPackage = nil, nil, nil, nil
		}
		for _, svc := range fdp.Service {
			for _, m := range svc.Method {
				if m.Options == nil {
					continue
				}
				proto.ClearExtension(m.Options, annotations.E_MethodSignature)
				if proto.Size(m.Options) == 0 {
					m.Options = nil
				}
			}
		}
		normalizeMessages(fdp.MessageType)
	}

	marshal := proto.MarshalOptions{Deterministic: true}
	x, err := marshal.Marshal(before)
	if err != nil {
		return false, err
	}
	y, err := marshal.Marshal(after)
	if err != nil {
		return false, err
	}

	return bytes.Equal(x, y), nil
}

// allowRequired copies a newly added field_behavior = REQUIRED onto the old
// descriptor, only where protovalidate already required the field.
func allowRequired(before, after []*descriptorpb.DescriptorProto) {
	for i := range min(len(before), len(after)) {
		allowRequired(before[i].NestedType, after[i].NestedType)
		for j := range min(len(before[i].Field), len(after[i].Field)) {
			old, updated := before[i].Field[j], after[i].Field[j]
			if old.Options == nil || updated.Options == nil || proto.HasExtension(old.Options, annotations.E_FieldBehavior) {
				continue
			}
			rules, _ := proto.GetExtension(old.Options, validate.E_Field).(*validate.FieldRules)
			added, _ := proto.GetExtension(updated.Options, annotations.E_FieldBehavior).([]annotations.FieldBehavior)
			if rules.GetRequired() && slices.Equal(added, []annotations.FieldBehavior{annotations.FieldBehavior_REQUIRED}) {
				proto.SetExtension(old.Options, annotations.E_FieldBehavior, added)
			}
		}
	}
}

func normalizeMessages(messages []*descriptorpb.DescriptorProto) {
	for _, m := range messages {
		normalizeMessages(m.NestedType)
		if m.Options != nil && proto.HasExtension(m.Options, annotations.E_Resource) {
			r := proto.GetExtension(m.Options, annotations.E_Resource).(*annotations.ResourceDescriptor)
			r.Singular, r.Plural = "", ""
			proto.SetExtension(m.Options, annotations.E_Resource, r)
		}
		for _, field := range m.Field {
			if field.Options == nil || !proto.HasExtension(field.Options, validate.E_Field) {
				continue
			}
			// Only a no-op for singular fields that track presence.
			tracksPresence := field.GetLabel() != descriptorpb.FieldDescriptorProto_LABEL_REPEATED
			rules := proto.GetExtension(field.Options, validate.E_Field).(*validate.FieldRules)
			if tracksPresence && rules.GetIgnore() == validate.Ignore_IGNORE_IF_ZERO_VALUE {
				rules.Ignore = nil
			}
			if proto.Size(rules) == 0 {
				proto.ClearExtension(field.Options, validate.E_Field)
			} else {
				proto.SetExtension(field.Options, validate.E_Field, rules)
			}
			if proto.Size(field.Options) == 0 {
				field.Options = nil
			}
		}
	}
}

func validateCategories(categories []string) error {
	if len(categories) == 0 {
		return nil
	}
	registry := lint.NewRuleRegistry()
	if err := rules.Add(registry); err != nil {
		return err
	}
	known := make(map[string]bool)
	for name := range registry {
		for _, id := range ruleCategories(name) {
			known[id] = true
		}
	}
	for _, c := range categories {
		if !known[strings.ToUpper(c)] {
			return fmt.Errorf("unknown category %q", c)
		}
	}

	return nil
}

func matchesFilter(bufID string, name lint.RuleName, opts FixOptions) bool {
	categories := ruleCategories(name)
	selects := func(filter string) bool {
		return strings.EqualFold(filter, bufID) ||
			strings.EqualFold(filter, string(name)) ||
			slices.Contains(categories, strings.ToUpper(filter))
	}

	if slices.ContainsFunc(opts.Except, selects) {
		return false
	}
	if len(opts.Categories) > 0 && !slices.ContainsFunc(opts.Categories, selects) {
		return false
	}

	return len(opts.Rules) == 0 || slices.ContainsFunc(opts.Rules, selects)
}

func applyReplacements(content []byte, reps []textReplacement) ([]byte, int) {
	lineOffsets := []int{0}
	for i, b := range content {
		if b == '\n' {
			lineOffsets = append(lineOffsets, i+1)
		}
	}

	// Bottom to top, right to left, so earlier offsets stay valid.
	sort.Slice(reps, func(i, j int) bool {
		if reps[i].startLine != reps[j].startLine {
			return reps[i].startLine > reps[j].startLine
		}
		return reps[i].startCol > reps[j].startCol
	})

	applied := 0
	lastStartByte := len(content) + 1
	for _, rep := range reps {
		if rep.startLine >= len(lineOffsets) || rep.endLine >= len(lineOffsets) {
			continue
		}
		startByte := lineOffsets[rep.startLine] + rep.startCol
		endByte := lineOffsets[rep.endLine] + rep.endCol
		// Skip invalid and overlapping spans.
		if startByte < 0 || endByte > len(content) || startByte > endByte || endByte > lastStartByte {
			continue
		}
		lastStartByte = startByte
		next := make([]byte, 0, len(content)-(endByte-startByte)+len(rep.newText))
		next = append(next, content[:startByte]...)
		next = append(next, rep.newText...)
		content = append(next, content[endByte:]...)
		applied++
	}

	return content, applied
}

func discoverProtoFiles(targets []string, customImports []string) ([]string, []string, error) {
	var files []string
	var importDirs []string

	for _, imp := range customImports {
		abs, err := filepath.Abs(imp)
		if err == nil {
			importDirs = append(importDirs, abs)
		}
	}

	for _, target := range targets {
		absTarget, err := filepath.Abs(target)
		if err != nil {
			return nil, nil, err
		}

		info, err := os.Stat(absTarget)
		if err != nil {
			return nil, nil, err
		}

		if !info.IsDir() {
			files = append(files, absTarget)
			importDirs = append(importDirs, filepath.Dir(absTarget))
			continue
		}

		importDirs = append(importDirs, absTarget)

		err = filepath.Walk(absTarget, func(path string, fi os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if !fi.IsDir() && strings.HasSuffix(path, ".proto") {
				abs, err := filepath.Abs(path)
				if err != nil {
					return err
				}
				files = append(files, abs)
			}
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
	}

	// Deduplicate importDirs
	seen := make(map[string]struct{})
	var uniqueDirs []string
	for _, d := range importDirs {
		if _, ok := seen[d]; !ok {
			seen[d] = struct{}{}
			uniqueDirs = append(uniqueDirs, d)
		}
	}

	return files, uniqueDirs, nil
}
