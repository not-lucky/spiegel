package patch_test

import (
	"testing"

	"github.com/spiegel-sync/spiegel/internal/patch"
)

func TestPatchParseApplyAndRoundTrip(t *testing.T) {
	// 1. Multi-file patch (modify + create + delete)
	diff := `--- a/app.go
+++ b/app.go
@@ -1,4 +1,4 @@
 package main
 
-const version = "1"
+const version = "2"
 // end
--- /dev/null
+++ b/new.txt
@@ -0,0 +1,2 @@
+hello
+world
--- a/old.txt
+++ /dev/null
@@ -1,1 +0,0 @@
-goodbye
`
	fps, err := patch.Parse(diff)
	if err != nil || len(fps) != 3 {
		t.Fatalf("Parse failed: len=%d err=%v", len(fps), err)
	}

	out, err := patch.Apply([]byte("package main\n\nconst version = \"1\"\n// end\n"), fps[0])
	if err != nil || string(out) != "package main\n\nconst version = \"2\"\n// end\n" {
		t.Fatalf("Apply modify mismatch: %q err=%v", string(out), err)
	}

	if !fps[1].IsCreate() {
		t.Fatal("expected fps[1] to be create")
	}
	outNew, err := patch.Apply(nil, fps[1])
	if err != nil || string(outNew) != "hello\nworld\n" {
		t.Fatalf("Apply create mismatch: %q err=%v", string(outNew), err)
	}

	if !fps[2].IsDelete() {
		t.Fatal("expected fps[2] to be delete")
	}
	if _, err := patch.Apply([]byte("goodbye\n"), fps[2]); err != nil {
		t.Fatalf("Apply delete failed: %v", err)
	}

	// 2. Context mismatch must fail
	if _, err := patch.Apply([]byte("wrong\ncontent\n"), fps[0]); err == nil {
		t.Fatal("expected context mismatch error")
	}

	// 3. No trailing newline preservation
	noNLDiff := "--- /dev/null\n+++ b/nonl.txt\n@@ -0,0 +1,1 @@\n+raw\n\\ No newline at end of file\n"
	nfp, err := patch.Parse(noNLDiff)
	if err != nil {
		t.Fatal(err)
	}
	resNoNL, err := patch.Apply(nil, nfp[0])
	if err != nil || string(resNoNL) != "raw" {
		t.Fatalf("no-newline create failed: %q err=%v", string(resNoNL), err)
	}

	// 4. GenerateUnifiedDiff -> Parse -> Apply exact round-trip
	orig := []byte("alpha\nbeta\ngamma\ndelta\n")
	want := []byte("alpha\nbeta2\ngamma\nepsilon\ndelta\n")
	gen := patch.GenerateUnifiedDiff("a/f.txt", "b/f.txt", orig, want)
	gfps, err := patch.Parse(gen)
	if err != nil {
		t.Fatalf("Parse(GenerateUnifiedDiff): %v\n%s", err, gen)
	}
	got, err := patch.Apply(orig, gfps[0])
	if err != nil || string(got) != string(want) {
		t.Fatalf("round-trip mismatch:\ngot:  %q\nwant: %q\nerr:  %v", string(got), string(want), err)
	}
}
