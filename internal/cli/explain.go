package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/luisdvss/docty/internal/index"
	"github.com/luisdvss/docty/internal/search"
	"github.com/spf13/cobra"
)

type explainReport struct {
	SchemaVersion int            `json:"schema_version"`
	Lang          string         `json:"lang"`
	Query         string         `json:"query"`
	IsSpanish     bool           `json:"is_spanish"`
	Expanded      bool           `json:"expanded"`
	FTSStrict     string         `json:"fts_strict"`
	FTSLoose      string         `json:"fts_loose,omitempty"`
	Candidates    []string       `json:"candidates,omitempty"`
	Hints         []string       `json:"hints,omitempty"`
	Matches       []explainMatch `json:"matches,omitempty"`
}

type explainMatch struct {
	Symbol  string  `json:"symbol"`
	Heading string  `json:"heading"`
	Rank    float64 `json:"rank"`
}

func newExplainCmd() *cobra.Command {
	return &cobra.Command{
		Use:               "explain [lang] <consulta>",
		Short:             "Explica cómo se interpreta y recupera una consulta",
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: completeQueryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			lang, rest := splitLang(cfg.DefaultLang, args)
			if len(rest) == 0 {
				return exitWith(2, "falta la consulta: docty explain %s <consulta>", lang)
			}
			return runExplain(cmd, lang, strings.Join(rest, " "))
		},
	}
}

func runExplain(cmd *cobra.Command, lang, query string) error {
	ctx := context.Background()
	ix, err := openIndex(lang)
	if err != nil {
		return err
	}
	defer ix.Close()

	if _, ok, err := ix.Source(ctx, lang); err != nil {
		return exitWith(3, "%v", err)
	} else if !ok {
		return exitWith(3, "el índice no contiene %s · ejecuta: docty update %s", lang, lang)
	}

	isES := search.IsSpanish(query)
	ftsStrict, expanded := search.ExpandQuery(query)
	if !expanded {
		ftsStrict = index.BuildMatchQuery(query)
	}
	ftsLoose, _ := search.ExpandQueryLoose(query)
	if ftsLoose == ftsStrict {
		ftsLoose = ""
	}

	report := explainReport{
		SchemaVersion: 1,
		Lang:          lang,
		Query:         query,
		IsSpanish:     isES,
		Expanded:      expanded,
		FTSStrict:     ftsStrict,
		FTSLoose:      ftsLoose,
	}

	q := strings.TrimSpace(query)
	if !strings.Contains(q, " ") {
		if cands, err := ix.Candidates(ctx, lang, q, 10); err == nil {
			for _, c := range cands {
				report.Candidates = append(report.Candidates, c.Symbol)
			}
		}
	}

	for _, h := range symbolHints(ctx, ix, lang, query) {
		report.Hints = append(report.Hints, h.Symbol)
	}

	matches, err := ix.Search(ctx, lang, query, 10)
	if err != nil {
		return exitWith(3, "%v", err)
	}
	for _, m := range matches {
		report.Matches = append(report.Matches, explainMatch{
			Symbol:  m.Doc.Symbol,
			Heading: m.Heading,
			Rank:    m.Rank,
		})
	}

	if flagJSON {
		return writeJSON(cmd, report)
	}

	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "Consulta:  %s (%s)\n", report.Query, report.Lang)
	fmt.Fprintf(out, "Español:   %v (expandida: %v)\n", report.IsSpanish, report.Expanded)
	fmt.Fprintf(out, "FTS:       %s\n", report.FTSStrict)
	if report.FTSLoose != "" {
		fmt.Fprintf(out, "FTS laxa:  %s\n", report.FTSLoose)
	}
	if len(report.Candidates) > 0 {
		fmt.Fprintf(out, "Candidatos: %s\n", strings.Join(report.Candidates, ", "))
	}
	if len(report.Hints) > 0 {
		fmt.Fprintf(out, "Hints:     %s\n", strings.Join(report.Hints, ", "))
	}
	if len(report.Matches) == 0 {
		fmt.Fprintln(out, "Resultados: ninguno")
		return nil
	}
	fmt.Fprintln(out, "Resultados:")
	for i, m := range report.Matches {
		fmt.Fprintf(out, "  %2d. %-34s %-24s (%.4f)\n", i+1, m.Symbol, m.Heading, m.Rank)
	}
	return nil
}
