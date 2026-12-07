package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"

	"github.com/toikarin/sgf"
)

type reviewDocument struct {
	SchemaVersion int              `json:"schemaVersion"`
	Size          int              `json:"size"`
	InitialBoard  []string         `json:"initialBoard"`
	Moves         []reviewMove     `json:"moves"`
	Positions     []reviewPosition `json:"positions"`
}

type reviewMove struct {
	Color string   `json:"color"`
	Point *[2]int  `json:"point"`
	Board []string `json:"board"`
	GTP   string   `json:"gtp"`
}

type reviewPosition struct {
	BlackWinrate   float64           `json:"blackWinrate"`
	BlackScoreLead float64           `json:"blackScoreLead"`
	Candidates     []reviewCandidate `json:"candidates"`
	Ownership      []float64         `json:"ownership,omitempty"`
}

type reviewCandidate struct {
	Move         string   `json:"move"`
	BlackWinrate float64  `json:"blackWinrate"`
	Visits       int      `json:"visits"`
	PV           []string `json:"pv"`
}

func runReview(opts *options, stdout io.Writer) error {
	collection, err := sgf.ParseSgfFile(opts.inputPath)
	if err != nil {
		return err
	}
	if len(collection.GameTrees) != 1 {
		return fmt.Errorf("review requires exactly one SGF game, found %d", len(collection.GameTrees))
	}
	game := collection.GameTrees[0]
	initial, moves, err := reviewLine(game, opts.variationPath)
	if err != nil {
		return err
	}
	rule, err := koRuleFromGame(game)
	if err != nil {
		return err
	}
	frames, err := actionsToFrameSpecs(initial, moves, rule)
	if err != nil {
		return fmt.Errorf("replaying SGF: %w", err)
	}
	if opts.reviewQuery != "" {
		info, err := gameInfoFromGame(game)
		if err != nil {
			return err
		}
		q, err := reviewBatchQuery(opts.reviewQuery, initial, moves, info)
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(q)
	}
	doc := reviewDocument{SchemaVersion: 1, Size: initial.size, InitialBoard: reviewRows(initial), Moves: make([]reviewMove, len(moves))}
	for i, a := range moves {
		m := a.move
		r := reviewMove{Color: reviewColor(m), GTP: reviewGTP(m, initial.size), Board: reviewRows(frames[i].state)}
		if !m.pass {
			r.Point = &[2]int{m.x, m.y}
		}
		doc.Moves[i] = r
	}
	if opts.reviewAnalysis != "" {
		f, err := os.Open(opts.reviewAnalysis)
		if err != nil {
			return err
		}
		defer f.Close()
		doc.Positions, err = readReviewPositions(f, len(moves)+1, initial.size)
		if err != nil {
			return fmt.Errorf("%s: %w", opts.reviewAnalysis, err)
		}
	}
	b, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	return saveBytes(opts.reviewJSON, append(b, '\n'))
}

// Fold leading setup nodes into turn zero. Annotation-only nodes never advance a turn.
func reviewLine(game *sgf.GameTree, path []int) (*boardState, []*action, error) {
	root, err := rootNode(game)
	if err != nil {
		return nil, nil, err
	}
	seenRoot := map[string]bool{}
	for _, p := range root.Properties {
		switch p.Ident {
		case "GM", "SZ", "RU", "KM", "HA", "PL":
			if len(p.Values) != 1 || seenRoot[p.Ident] {
				return nil, nil, fmt.Errorf("ambiguous root property %s", p.Ident)
			}
			seenRoot[p.Ident] = true
		}
	}
	if gm := propertyValues(root, "GM"); gm != nil && gm[0] != "1" {
		return nil, nil, fmt.Errorf("review supports Go (GM[1]) only")
	}
	size, err := boardSizeFromGame(game)
	if err != nil {
		return nil, nil, err
	}
	if size < 2 || size > 25 {
		return nil, nil, fmt.Errorf("review requires a square board of size 2..25, got %d", size)
	}
	actions, err := actionsFromGame(game, size, path)
	if err != nil {
		return nil, nil, err
	}
	initial := newBoardState(size)
	moves := make([]*action, 0, len(actions))
	var explicitPlayer uint8
	for _, a := range actions {
		if len(a.setups) > 0 || a.toPlay != background {
			if len(moves) > 0 || a.move != nil {
				return nil, nil, fmt.Errorf("setup or PL mixed with or following a move is not representable in review JSON")
			}
			seen := map[point]bool{}
			for _, edit := range a.setups {
				p := point{edit.x, edit.y}
				if seen[p] {
					return nil, nil, fmt.Errorf("repeated setup point at %s", toGTPMove(p.x, p.y, size))
				}
				seen[p] = true
				initial.applyBoardEdit(edit)
			}
			if a.toPlay != background {
				explicitPlayer = a.toPlay
			}
		}
		if a.move != nil {
			moves = append(moves, a)
		}
	}
	// A zero-liberty group in initialStones may be removed by KataGo during setup.
	seen := make(map[point]bool)
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			if initial.get(x, y) == background || seen[point{x, y}] {
				continue
			}
			group, liberties := initial.groupAt(x, y)
			if liberties == 0 {
				return nil, nil, fmt.Errorf("initial group at %s has no liberties", toGTPMove(x, y, size))
			}
			for _, p := range group {
				seen[p] = true
			}
		}
	}
	if ha := propertyValues(root, "HA"); ha != nil {
		n, err := strconv.Atoi(ha[0])
		if err != nil || n < 0 || len(ha) != 1 {
			return nil, nil, fmt.Errorf("invalid handicap HA%q", ha)
		}
		if n > 0 {
			stones := 0
			for _, c := range initial.points {
				if c == black {
					stones++
				}
			}
			if stones != n {
				return nil, nil, fmt.Errorf("HA[%d] requires %d explicit black setup stones, found %d", n, n, stones)
			}
			if n >= 2 {
				initial.toPlay = white
			}
		}
	}
	if explicitPlayer != background {
		initial.toPlay = explicitPlayer
	} else if len(moves) > 0 && moves[0].move.white {
		initial.toPlay = white
	}
	return initial, moves, nil
}

func reviewRows(b *boardState) []string {
	rows := make([]string, b.size)
	row := make([]byte, b.size)
	for y := range rows {
		for x := range row {
			row[x] = ".BW"[b.get(x, y)]
		}
		rows[y] = string(row)
	}
	return rows
}

func reviewGTP(m *move, size int) string {
	if m.pass {
		return "pass"
	}
	return moveToGTP(m, size)
}

func reviewColor(m *move) string {
	if m.white {
		return "W"
	}
	return "B"
}

func reviewBatchQuery(id string, initial *boardState, moves []*action, info *gameInfo) (katagoAnalysisQuery, error) {
	var q katagoAnalysisQuery
	// Do not replace unknown or absent SGF rules/komi with engine guesses.
	rules := strings.ToLower(strings.TrimSpace(info.rules))
	switch rules {
	case "japanese", "chinese", "korean", "aga", "aga-button", "chinese-ogs", "chinese-kgs", "stone-scoring", "tromp-taylor":
	case "new zealand", "new-zealand", "nz":
		rules = "new-zealand"
	case "tromp taylor":
		rules = "tromp-taylor"
	default:
		return q, fmt.Errorf("missing or unsupported SGF rules RU[%s]", info.rules)
	}
	komi := parseKomiValue(info.komi)
	if komi == nil || math.IsNaN(*komi) || math.Abs(*komi) > 400 || math.Trunc(*komi*2) != *komi*2 {
		return q, fmt.Errorf("missing or unsupported SGF komi KM[%s]", info.komi)
	}
	visits, err := katagoVisitsForStrength("strong")
	if err != nil {
		return q, err
	}
	q = katagoAnalysisQuery{
		ID:               id,
		InitialPlayer:    playerColorCode(initial.toPlay),
		InitialStones:    initial.kataGoInitialStones(),
		Rules:            rules,
		Komi:             komi,
		BoardXSize:       initial.size,
		BoardYSize:       initial.size,
		MaxVisits:        visits,
		Moves:            make([][]string, len(moves)),
		AnalyzeTurns:     make([]int, len(moves)+1),
		IncludeOwnership: true,
		OverrideSettings: map[string]string{"reportAnalysisWinratesAs": "BLACK"},
	}
	expectWhite := initial.toPlay == white
	for i, a := range moves {
		if a.move.white != expectWhite {
			return q, fmt.Errorf("turn %d conflicts with player to move; refusing ambiguous batch analysis", i+1)
		}
		expectWhite = !expectWhite
		q.Moves[i] = []string{reviewColor(a.move), reviewGTP(a.move, initial.size)}
		q.AnalyzeTurns[i+1] = i + 1
	}
	return q, nil
}
