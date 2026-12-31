package main

import (
	"context"
	"database/sql"
	"sort"
	"strings"
	"unicode"
)

// Typo tolerance, used only when the normal search finds nothing. Each word
// that matches nothing in the search index is replaced by the closest words
// that are in it. To stay quick on large catalogues, only index words that
// start with the typed word's first or second letter are compared.

const maxAlternatives = 10

// allowedTypos is small for short words, where one change makes another word.
func allowedTypos(n int) int {
	switch {
	case n < 4:
		return 0
	case n < 8:
		return 1
	}
	return 2
}

// typoDistance counts the edits (insert, delete, replace or swap neighbours)
// needed to turn typed into the start of term.
func typoDistance(typed, term []rune) int {
	var before []int
	prev := make([]int, len(term)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(typed); i++ {
		cur := make([]int, len(term)+1)
		cur[0] = i
		for j := 1; j <= len(term); j++ {
			cost := 1
			if typed[i-1] == term[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			if i > 1 && j > 1 && typed[i-1] == term[j-2] && typed[i-2] == term[j-1] {
				cur[j] = min(cur[j], before[j-2]+1)
			}
		}
		before, prev = prev, cur
	}
	// The smallest value in the last row: the rest of term is not held
	// against it, in line with the normal search matching word beginnings.
	best := prev[0]
	for _, d := range prev {
		best = min(best, d)
	}
	return best
}

// fuzzyQuery returns an FTS5 query with misspelled words corrected, or "" when
// there is nothing to correct or no close word exists.
func fuzzyQuery(ctx context.Context, db *sql.DB, q string) (string, error) {
	// A temporary view of the index's words, so nothing is added to the
	// catalogue or its backups.
	if _, err := db.ExecContext(ctx, `CREATE VIRTUAL TABLE IF NOT EXISTS temp.files_vocab USING fts5vocab(main,files_fts,'row')`); err != nil {
		return "", err
	}
	words := strings.FieldsFunc(strings.ToLower(q), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.Is(unicode.Co, r)
	})
	corrected := false
	for i, word := range words {
		exact := `"` + word + `"*`
		var found int
		err := db.QueryRowContext(ctx, `SELECT 1 FROM temp.files_vocab WHERE term>=? AND term<? LIMIT 1`, word, rangeUpper(word)).Scan(&found)
		if err == nil {
			words[i] = exact
			continue
		}
		if err != sql.ErrNoRows {
			return "", err
		}
		alternatives, err := closeWords(ctx, db, []rune(word))
		if err != nil || len(alternatives) == 0 {
			return "", err
		}
		words[i] = "(" + strings.Join(alternatives, " OR ") + ")"
		corrected = true
	}
	if !corrected {
		return "", nil
	}
	return strings.Join(words, " AND "), nil
}

func closeWords(ctx context.Context, db *sql.DB, word []rune) ([]string, error) {
	limit := allowedTypos(len(word))
	// Numbers are left alone: a different year or episode is not a typo.
	if limit == 0 || strings.IndexFunc(string(word), unicode.IsNumber) >= 0 {
		return nil, nil
	}
	type candidate struct {
		term       string
		typos, use int
	}
	var found []candidate
	starts := []string{string(word[0])}
	if word[1] != word[0] {
		starts = append(starts, string(word[1]))
	}
	for _, start := range starts {
		rows, err := db.QueryContext(ctx, `SELECT term,doc FROM temp.files_vocab WHERE term>=? AND term<?`, start, rangeUpper(start))
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var c candidate
			if err := rows.Scan(&c.term, &c.use); err != nil {
				rows.Close()
				return nil, err
			}
			term := []rune(c.term)
			if len(term) < len(word)-limit {
				continue
			}
			// Anything past this length cannot change the result.
			term = term[:min(len(term), len(word)+limit)]
			if c.typos = typoDistance(word, term); c.typos <= limit {
				found = append(found, c)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	// Fewest typos first, then the most common word.
	sort.Slice(found, func(i, j int) bool {
		if found[i].typos != found[j].typos {
			return found[i].typos < found[j].typos
		}
		return found[i].use > found[j].use
	})
	var out []string
	for _, c := range found[:min(len(found), maxAlternatives)] {
		out = append(out, `"`+strings.ReplaceAll(c.term, `"`, `""`)+`"*`)
	}
	return out, nil
}
