package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Exercise the actual flag parsing, dispatch, exit status, and stdout contract.
func TestReviewCommandProcess(t *testing.T) {
	if os.Getenv("SGF2GIF_TEST_REVIEW_CLI") != "1" {
		return
	}
	os.Args = append([]string{"sgf2gif"}, os.Args[3:]...)
	main()
	os.Exit(0)
}

func reviewCLI(t *testing.T, success bool, args ...string) string {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestReviewCommandProcess$", "--"}, args...)...)
	cmd.Env = append(os.Environ(), "SGF2GIF_TEST_REVIEW_CLI=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if (err == nil) != success {
		t.Fatalf("%v: %v; stderr: %s", args, err, &stderr)
	}
	if !success && (len(out) != 0 || stderr.Len() == 0) {
		t.Fatalf("failed command stdout=%q stderr=%q", out, &stderr)
	}
	return string(out)
}

func reviewFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func reviewTempFile(t *testing.T, filename, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), filename)
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func checkReviewJSON(t *testing.T, got, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Fatalf("got %s\nwant %s", got, want)
	}
}

const reviewSGF = "testdata/review-capture.sgf"

func TestReviewReplayAndOfflineAnalysis(t *testing.T) {
	const raw = `{"schemaVersion":1,"size":5,"initialBoard":["W....","B....",".....",".....","....."],"moves":[{"color":"B","point":[1,0],"board":[".B...","B....",".....",".....","....."],"gtp":"B5"},{"color":"W","point":null,"board":[".B...","B....",".....",".....","....."],"gtp":"pass"},{"color":"B","point":[4,4],"board":[".B...","B....",".....",".....","....B"],"gtp":"E1"}],"positions":null}`
	const positions = `[{"blackWinrate":0.5,"blackScoreLead":0,"candidates":[{"move":"B5","blackWinrate":0.75,"visits":998,"pv":["B5","pass"]}]},{"blackWinrate":0.25,"blackScoreLead":-3.5,"candidates":[{"move":"pass","blackWinrate":0.2,"visits":64,"pv":["pass","E1"]}]},{"blackWinrate":0.7,"blackScoreLead":1,"candidates":[]},{"blackWinrate":0.8,"blackScoreLead":2.5,"candidates":[]}]`
	out := filepath.Join(t.TempDir(), "review.json")
	args := []string{"-review-json", out, "-input", reviewSGF}
	if stdout := reviewCLI(t, true, args...); stdout != "" {
		t.Fatal(stdout)
	}
	checkReviewJSON(t, reviewFile(t, out), raw)
	reviewCLI(t, true, append(args, "-review-analysis", "testdata/review-responses.jsonl")...)
	checkReviewJSON(t, reviewFile(t, out), strings.Replace(raw, `"positions":null`, `"positions":`+positions, 1))
}

func TestReviewBatchQuery(t *testing.T) {
	visits, err := katagoVisitsForStrength("strong")
	if err != nil {
		t.Fatal(err)
	}
	stdout := reviewCLI(t, true, "-review-query", "two words", "-input", reviewSGF)
	if strings.Count(stdout, "\n") != 1 {
		t.Fatalf("expected one JSONL request: %q", stdout)
	}
	checkReviewJSON(t, stdout, fmt.Sprintf(`{"id":"two words","boardXSize":5,"boardYSize":5,"rules":"japanese","komi":0.5,"initialPlayer":"B","initialStones":[["W","A5"],["B","A4"]],"moves":[["B","B5"],["W","pass"],["B","E1"]],"analyzeTurns":[0,1,2,3],"includeOwnership":true,"maxVisits":%d,"overrideSettings":{"reportAnalysisWinratesAs":"BLACK"}}`, visits))
}

func TestReviewOwnershipParsing(t *testing.T) {
	lines := strings.Split(strings.TrimSpace(reviewFile(t, "testdata/review-responses.jsonl")), "\n")
	withOwnership := func(values, line string) string {
		return strings.Replace(line, `{"id":"fixture","turnNumber":0,`,
			`{"id":"fixture","turnNumber":0,"ownership":`+values+`,`, 1)
	}
	analysis := func(values string) string {
		out := make([]string, len(lines))
		for i, line := range lines {
			out[i] = withOwnership(values, line)
		}
		return strings.Join(out, "\n")
	}
	valid := "[" + strings.Repeat("0.5,", 24) + "0.5]"
	out := filepath.Join(t.TempDir(), "review.json")
	reviewCLI(t, true, "-review-json", out, "-input", reviewSGF,
		"-review-analysis", reviewTempFile(t, "in.jsonl", analysis(valid)))
	var doc struct {
		Positions []map[string]any `json:"positions"`
	}
	if err := json.Unmarshal([]byte(reviewFile(t, out)), &doc); err != nil {
		t.Fatal(err)
	}
	ownership, ok := doc.Positions[0]["ownership"].([]any)
	if !ok || len(ownership) != 25 || ownership[0] != 0.5 {
		t.Fatalf("ownership not carried through: %v", doc.Positions[0]["ownership"])
	}

	for name, values := range map[string]string{
		"short": "[" + strings.Repeat("0.5,", 23) + "0.5]",
		"wide":  "2",
	} {
		t.Run(name, func(t *testing.T) {
			out := reviewTempFile(t, "out.json", "unchanged")
			reviewCLI(t, false, "-review-json", out, "-input", reviewSGF,
				"-review-analysis", reviewTempFile(t, "in.jsonl", analysis(values)))
			if reviewFile(t, out) != "unchanged" {
				t.Fatal("overwrote previous output")
			}
		})
	}
}

func TestReviewZeroMovesHandicap(t *testing.T) {
	in := reviewTempFile(t, "setup.sgf", "(;GM[1]SZ[9]RU[Chinese]KM[0]HA[2]AB[aa][ii])")
	out := filepath.Join(t.TempDir(), "review.json")
	reviewCLI(t, true, "-review-json", out, "-input", in)
	var raw map[string]any
	if err := json.Unmarshal([]byte(reviewFile(t, out)), &raw); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(raw["moves"], []any{}) {
		t.Fatal(raw)
	}
	var q map[string]any
	if err := json.Unmarshal([]byte(reviewCLI(t, true, "-review-query", "h", "-input", in)), &q); err != nil {
		t.Fatal(err)
	}
	if q["initialPlayer"] != "W" || !reflect.DeepEqual(q["initialStones"], []any{[]any{"B", "A9"}, []any{"B", "J1"}}) || !reflect.DeepEqual(q["analyzeTurns"], []any{float64(0)}) || !reflect.DeepEqual(q["moves"], []any{}) {
		t.Fatal(q)
	}
}

func TestReviewRejectsBadFinalsWithoutOverwriting(t *testing.T) {
	lines := strings.Split(strings.TrimSpace(reviewFile(t, "testdata/review-responses.jsonl")), "\n")
	good := strings.Join(lines, "\n")
	for name, bad := range map[string]string{
		"missing": strings.Join(lines[:4], "\n"), "duplicate": good + "\n" + lines[1],
		"out-of-range":       strings.Replace(good, `"turnNumber":3`, `"turnNumber":4`, 1),
		"negative":           strings.Replace(good, `"turnNumber":3`, `"turnNumber":-1`, 1),
		"missing-turn":       strings.Replace(good, `"turnNumber":0,`, ``, 1),
		"missing-score":      strings.Replace(good, `,"scoreLead":2.5`, ``, 1),
		"bad-rate":           strings.Replace(good, `"winrate":0.8`, `"winrate":80`, 1),
		"missing-candidates": strings.Replace(good, `,"moveInfos":[]}`, `}`, 2),
		"missing-visits":     strings.Replace(good, `"visits":998,`, ``, 1),
		"missing-pv":         strings.Replace(good, `,"pv":["B5","pass"]`, ``, 1),
		"bad-pv":             strings.Replace(good, `["B5","pass"]`, `["B5","Z99"]`, 1),
		"mixed-ids":          strings.Replace(good, `"id":"fixture","turnNumber":3`, `"id":"other","turnNumber":3`, 1),
		"engine-error":       good + "\n" + `{"id":"fixture","error":"illegal move"}`, "syntax": good + "\n{",
	} {
		t.Run(name, func(t *testing.T) {
			out := reviewTempFile(t, "out.json", "unchanged")
			reviewCLI(t, false, "-review-json", out, "-input", reviewSGF, "-review-analysis", reviewTempFile(t, "in.jsonl", bad))
			if reviewFile(t, out) != "unchanged" {
				t.Fatal("overwrote previous output")
			}
		})
	}
}

func TestReviewRejectsUnsupportedReplay(t *testing.T) {
	for _, sgf := range []string{"(;GM[2]SZ[5])", "(;SZ[5:6])", "(;SZ[50000])", "(;SZ[5];B[aa];W[aa])", "(;SZ[5];B[aa];AW[bb])", "(;SZ[5];B[aa];PL[B])", "(;SZ[5]HA[2];W[bb])", "(;SZ[5]AB[aa]AW[aa])", "(;SZ[5])(;SZ[5])"} {
		t.Run(sgf, func(t *testing.T) {
			reviewCLI(t, false, "-review-json", filepath.Join(t.TempDir(), "out.json"), "-input", reviewTempFile(t, "in.sgf", sgf))
		})
	}
}

func TestReviewVariationSelection(t *testing.T) {
	in := reviewTempFile(t, "variations.sgf", "(;SZ[5]RU[Chinese]KM[0];B[aa](;W[bb])(;W[cc]))")
	for _, tc := range []struct{ path, want string }{{"", "B4"}, {"2", "C3"}} {
		args := []string{"-review-query", "q", "-input", in}
		if tc.path != "" {
			args = append(args, "-variation-path", tc.path)
		}
		var q struct{ Moves [][]string }
		if err := json.Unmarshal([]byte(reviewCLI(t, true, args...)), &q); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(q.Moves, [][]string{{"B", "A5"}, {"W", tc.want}}) {
			t.Fatal(q.Moves)
		}
	}
}

func TestReviewRejectsAmbiguousQuery(t *testing.T) {
	for _, root := range []string{"RU[Mystery]KM[0]", "KM[0]", "RU[Chinese]", "RU[Chinese]KM[abc]", "RU[Chinese]KM[NaN]", "RU[Chinese]KM[0.25]", "RU[Chinese]KM[0]AB[aa]AW[ab][ba]", "RU[Chinese]KM[7.5][0]", "RU[Chinese]KM[0]PL[W];B[aa]", "RU[Chinese]KM[0];B[aa];B[ab]"} {
		t.Run(root, func(t *testing.T) {
			reviewCLI(t, false, "-review-query", "q", "-input", reviewTempFile(t, "in.sgf", "(;SZ[5]"+root+")"))
		})
	}
}

func TestReviewRejectsConflictingFlags(t *testing.T) {
	for _, args := range [][]string{{"-review-json", "x"}, {"-review-query", "q", "-input", reviewSGF, "-review-json", "x"}, {"-review-analysis", "f", "in", "out"}, {"-review-query", "q", "-input", reviewSGF, "-katago-analyze"}, {"-review-json", "x", "-input", reviewSGF, "stray"}} {
		reviewCLI(t, false, args...)
	}
}
