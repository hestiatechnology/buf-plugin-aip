package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"
)

const fixInput = `syntax = "proto3";

package test.v1;

import "google/api/client.proto";

service LibraryService {
  rpc GetBook(GetBookRequest) returns (Book) {
    option (google.api.method_signature) = "wrong";
  }
  rpc GetShelf(GetShelfRequest) returns (Book) {
    option (google.api.method_signature) = "id";
  }
  // The suggestion would drop "revision", so this stays as it is.
  rpc GetPage(GetPageRequest) returns (Book) {
    option (google.api.method_signature) = "revision";
  }
}

message GetPageRequest {
  string name = 1;
  string revision = 2;
}

message GetBookRequest {
  string name = 1;
}

message GetShelfRequest {
  string id = 1;
}

message Book {
  string name = 1;
  uint32 total_pages = 2;
  string author_name = 3;
}
`

func writeProto(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.proto")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write proto file: %v", err)
	}

	return path
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("failed to read file: %v", err)
	}

	return string(data)
}

// Only the method signature whose fields exist is rewritten. Renames, type
// changes and signatures naming missing fields are left alone.
func TestAutoFixOnlyAppliesSafeFixes(t *testing.T) {
	path := writeProto(t, fixInput)
	results, err := FixFiles(context.Background(), []string{path}, FixOptions{})
	if err != nil {
		t.Fatalf("FixFiles failed: %v", err)
	}
	if len(results) != 1 || results[0].Fixed != 1 {
		t.Fatalf("expected exactly one fix, got %+v", results)
	}
	want := strings.Replace(fixInput, `= "wrong";`, `= "name";`, 1)
	if got := readFile(t, path); got != want {
		t.Errorf("unexpected result:\n%s", got)
	}
	if _, err := compileFiles(context.Background(), []string{"test.proto"}, []string{filepath.Dir(path)}, nil); err != nil {
		t.Errorf("fixed file does not compile: %v", err)
	}
}

func TestAutoFixFilter(t *testing.T) {
	for name, opts := range map[string]FixOptions{
		"other rule":      {Rules: []string{"AIP_0191_JAVA_PACKAGE"}, Except: []string{"AIP_0191_JAVA_PACKAGE"}},
		"except category": {Except: []string{"AIP_CRUD"}},
	} {
		path := writeProto(t, fixInput)
		if _, err := FixFiles(context.Background(), []string{path}, opts); err != nil {
			t.Fatalf("%s: FixFiles failed: %v", name, err)
		}
		if got := readFile(t, path); got != fixInput {
			t.Errorf("%s: file should be unchanged:\n%s", name, got)
		}
	}
}

// Preset categories used to match nothing, which read as a clean result.
func TestAutoFixPresetCategories(t *testing.T) {
	for _, category := range []string{"AIP", "AIP_CORE", "AIP_RECOMMENDED", "AIP_CRUD", "AIP_NOLANG", "AIP_0131"} {
		path := writeProto(t, fixInput)
		results, err := FixFiles(context.Background(), []string{path}, FixOptions{Categories: []string{category}})
		if err != nil {
			t.Fatalf("%s: FixFiles failed: %v", category, err)
		}
		if len(results) != 1 {
			t.Errorf("%s: expected a fix, got %+v", category, results)
		}
	}

	_, err := FixFiles(context.Background(), []string{writeProto(t, fixInput)}, FixOptions{Categories: []string{"AIP_TYPO"}})
	if err == nil {
		t.Error("expected an error for an unknown category")
	}
}

func TestAutoFixDryRun(t *testing.T) {
	path := writeProto(t, fixInput)
	results, err := FixFiles(context.Background(), []string{path}, FixOptions{DryRun: true, Diff: true})
	if err != nil {
		t.Fatalf("FixFiles failed: %v", err)
	}
	if len(results) != 1 || !strings.Contains(results[0].Diff, `+    option (google.api.method_signature) = "name";`) {
		t.Fatalf("unexpected dry-run result: %+v", results)
	}
	if readFile(t, path) != fixInput {
		t.Errorf("file on disk was modified in dry-run mode")
	}
}

const astInput = `edition = "2023";

package test.v1;

import "buf/validate/validate.proto";
import "google/api/resource.proto";

service BookService {
  rpc GetBook(GetBookRequest) returns (Book);
  rpc ListBooks(ListBooksRequest) returns (Book) {}
}

message GetBookRequest {
  string name = 1 [(buf.validate.field).required = true];
}

message ListBooksRequest {
  string page_token = 1 [(buf.validate.field) = {
    ignore: IGNORE_IF_ZERO_VALUE,
    string: {min_len: 1}
  }];
  string filter = 2 [(buf.validate.field).ignore = IGNORE_IF_ZERO_VALUE];
  repeated string tags = 3 [(buf.validate.field).ignore = IGNORE_IF_ZERO_VALUE];
}

message Book {
  option (google.api.resource) = {
    type: "test.example.com/Book"
    pattern: "books/{book}"
  };

  string name = 1;
  string title = 2; // The title.
}
`

func TestAutoFixSyntaxTree(t *testing.T) {
	path := writeProto(t, astInput)
	if _, err := FixFiles(context.Background(), []string{path}, FixOptions{}); err != nil {
		t.Fatalf("FixFiles failed: %v", err)
	}
	got := readFile(t, path)
	for _, want := range []string{
		`import "google/api/client.proto";`,
		`import "google/api/field_behavior.proto";`,
		`option (google.api.method_signature) = "name";`,
		`string name = 1 [(buf.validate.field).required = true, (google.api.field_behavior) = REQUIRED];`,
		"string page_token = 1 [(buf.validate.field) = {\n    string: {min_len: 1}\n  }];",
		"string filter = 2;",
		// A repeated field tracks no presence, so its ignore is meaningful.
		"repeated string tags = 3 [(buf.validate.field).ignore = IGNORE_IF_ZERO_VALUE];",
		`singular: "book"`,
		"  // The title.\n  string title = 2;\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}

	results, err := FixFiles(context.Background(), []string{path}, FixOptions{})
	if err != nil || len(results) != 0 {
		t.Errorf("a second run should do nothing, got %+v, %v", results, err)
	}
}

func TestSameContractRejectsOtherChanges(t *testing.T) {
	compile := func(content string) protoreflect.FileDescriptor {
		path := writeProto(t, content)
		files, err := compileFiles(context.Background(), []string{"test.proto"}, []string{filepath.Dir(path)}, nil)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}

		return files[0]
	}
	original := compile(astInput)
	for name, change := range map[string][2]string{
		"renamed field":         {"string title = 2;", "string heading = 2;"},
		"changed rule":          {"min_len: 1", "min_len: 2"},
		"meaningful ignore":     {"repeated string tags = 3 [(buf.validate.field).ignore = IGNORE_IF_ZERO_VALUE];", "repeated string tags = 3;"},
		"changed resource type": {"test.example.com/Book", "test.example.com/Tome"},
	} {
		same, err := sameContract(original, compile(strings.Replace(astInput, change[0], change[1], 1)))
		if err != nil || same {
			t.Errorf("%s: expected a difference (err %v)", name, err)
		}
	}
}

func TestAutoFixLeavesAcronymSingular(t *testing.T) {
	input := strings.ReplaceAll(astInput, "Book {", "DPP {")
	input = strings.ReplaceAll(input, "(Book)", "(DPP)")
	input = strings.Replace(input, "example.com/Book", "example.com/DPP", 1)
	path := writeProto(t, input)
	if _, err := FixFiles(context.Background(), []string{path}, FixOptions{}); err != nil {
		t.Fatalf("FixFiles failed: %v", err)
	}
	if got := readFile(t, path); strings.Contains(got, `"dPP`) {
		t.Errorf("mangled acronym:\n%s", got)
	}
}

func TestAutoFixSkipsMismatchedResourceType(t *testing.T) {
	path := writeProto(t, strings.Replace(astInput, "example.com/Book", "example.com/Shelf", 1))
	if _, err := FixFiles(context.Background(), []string{path}, FixOptions{}); err != nil {
		t.Fatalf("FixFiles failed: %v", err)
	}
	if got := readFile(t, path); strings.Contains(got, "singular:") {
		t.Errorf("singular added to a mistyped resource:\n%s", got)
	}
}
