package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"
)

// Pointers distinguish valid zero values (especially turn zero) from missing data.
type reviewFinal struct {
	ID           *string `json:"id"`
	Turn         *int    `json:"turnNumber"`
	DuringSearch bool    `json:"isDuringSearch"`
	NoResults    bool    `json:"noResults"`
	Error        string  `json:"error"`
	Warning      string  `json:"warning"`
	Root         struct {
		Winrate   *float64 `json:"winrate"`
		ScoreLead *float64 `json:"scoreLead"`
	} `json:"rootInfo"`
	Ownership []float64 `json:"ownership"`
	Moves     []struct {
		Move    string   `json:"move"`
		Winrate *float64 `json:"winrate"`
		Visits  *int     `json:"visits"`
		PV      []string `json:"pv"`
	} `json:"moveInfos"`
}

func readReviewPositions(r io.Reader, count, size int) ([]reviewPosition, error) {
	result := make([]reviewPosition, count)
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 64*1024), 16*1024*1024)
	var id *string
	for line := 1; scan.Scan(); line++ {
		data := bytes.TrimSpace(scan.Bytes())
		if len(data) == 0 {
			continue
		}
		var f reviewFinal
		if err := json.Unmarshal(data, &f); err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		if f.Error != "" || f.Warning != "" {
			return nil, fmt.Errorf("line %d: KataGo diagnostic: %s%s", line, f.Error, f.Warning)
		}
		// A split batch file may omit IDs throughout, but must never mix requests.
		if f.ID != nil {
			if id != nil && *id != *f.ID {
				return nil, fmt.Errorf("line %d: mixed KataGo query IDs %q and %q", line, *id, *f.ID)
			}
			id = f.ID
		}
		if f.DuringSearch {
			continue
		}
		if f.Turn == nil || *f.Turn < 0 || *f.Turn >= count {
			return nil, fmt.Errorf("line %d: final turnNumber missing or outside 0..%d", line, count-1)
		}
		turn := *f.Turn
		if result[turn].Candidates != nil {
			return nil, fmt.Errorf("line %d: duplicate final for turn %d", line, turn)
		}
		p, err := f.position(size)
		if err != nil {
			return nil, fmt.Errorf("line %d (turn %d): %w", line, turn, err)
		}
		result[turn] = p
	}
	if err := scan.Err(); err != nil {
		return nil, err
	}
	for i, p := range result {
		if p.Candidates == nil {
			return nil, fmt.Errorf("missing final for turn %d", i)
		}
	}
	return result, nil
}

func (f *reviewFinal) position(size int) (reviewPosition, error) {
	var p reviewPosition
	if f.NoResults || !validReviewWinrate(f.Root.Winrate) || f.Root.ScoreLead == nil || f.Moves == nil {
		return p, fmt.Errorf("expected rootInfo.winrate in [0,1], rootInfo.scoreLead, and moveInfos array")
	}
	p = reviewPosition{BlackWinrate: *f.Root.Winrate, BlackScoreLead: *f.Root.ScoreLead, Candidates: make([]reviewCandidate, len(f.Moves))}
	if f.Ownership != nil {
		if len(f.Ownership) != size*size {
			return p, fmt.Errorf("ownership has %d values, want %d", len(f.Ownership), size*size)
		}
		for _, v := range f.Ownership {
			if math.IsNaN(v) || v < -1 || v > 1 {
				return p, fmt.Errorf("ownership value %v outside [-1,1]", v)
			}
		}
		p.Ownership = f.Ownership
	}
	for i, m := range f.Moves {
		if !validReviewWinrate(m.Winrate) || m.Visits == nil || *m.Visits < 0 || m.PV == nil {
			return p, fmt.Errorf("moveInfos[%d]: expected winrate in [0,1], nonnegative visits, and pv array", i)
		}
		move, err := normalizeReviewGTP(m.Move, size)
		if err != nil {
			return p, err
		}
		for j, v := range m.PV {
			m.PV[j], err = normalizeReviewGTP(v, size)
			if err != nil {
				return p, fmt.Errorf("moveInfos[%d].pv[%d]: %w", i, j, err)
			}
		}
		p.Candidates[i] = reviewCandidate{Move: move, BlackWinrate: *m.Winrate, Visits: *m.Visits, PV: m.PV}
	}
	return p, nil
}

func validReviewWinrate(v *float64) bool { return v != nil && *v >= 0 && *v <= 1 }

func normalizeReviewGTP(value string, size int) (string, error) {
	x, y, pass, err := parseGTPMove(value, size)
	if err != nil {
		return "", err
	}
	if pass {
		return "pass", nil
	}
	move := toGTPMove(x, y, size)
	if !strings.EqualFold(move, value) {
		return "", fmt.Errorf("invalid GTP move %q", value)
	}
	return move, nil
}
