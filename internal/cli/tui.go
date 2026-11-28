package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/luisdvss/docty/internal/config"
	"github.com/luisdvss/docty/internal/index"
	"github.com/luisdvss/docty/internal/llm"
	"github.com/luisdvss/docty/internal/tui"
	"github.com/spf13/cobra"
)

func newTUICmd() *cobra.Command {
	return &cobra.Command{
		Use:   "tui [lang]",
		Short: "Explorador interactivo de la documentación",
		Long: `Abre un navegador de documentación en la terminal.

Escribe para buscar, mueve el cursor con las flechas y pulsa Enter para abrir
una página. Con "a" se pide una respuesta al modelo configurado y con "o" se
abre la fuente en el navegador.

Ejemplos:
  docty tui
  docty tui js`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			stdin, ok := cmd.InOrStdin().(*os.File)
			if !ok || !isTerminalWriter(stdin) || !isTerminalWriter(cmd.OutOrStdout()) {
				return exitWith(2, "docty tui necesita una terminal interactiva")
			}
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			lang := cfg.DefaultLang
			if len(args) == 1 {
				lang = args[0]
			}

			ix, err := openIndex(lang)
			if err != nil {
				return err
			}
			defer ix.Close()

			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			if _, ok, err := ix.Source(ctx, lang); err != nil {
				return exitWith(3, "%v", err)
			} else if !ok {
				return exitWith(3, "el índice no contiene %s · ejecuta: docty update %s", lang, lang)
			}

			model := tui.New(tui.Options{
				Lang:     lang,
				Searcher: ix,
				Ask:      newTUIAssistant(cfg, ix, lang),
				Color:    tuiColor(),
			})
			program := tea.NewProgram(model, tea.WithAltScreen(), tea.WithMouseCellMotion())
			if _, err := program.Run(); err != nil {
				return exitWith(3, "%v", err)
			}
			return nil
		},
	}
}

// tuiColor reports whether the interactive browser may use ANSI styles. It
// ignores the output format because the TUI always owns the terminal.
func tuiColor() bool {
	if flagNoColor {
		return false
	}
	_, noColor := os.LookupEnv("NO_COLOR")
	return !noColor
}

// newTUIAssistant adapts retrieval plus LLM synthesis to the TUI callback.
func newTUIAssistant(cfg config.Config, ix *index.Index, lang string) tui.AskFunc {
	return func(ctx context.Context, question string, w io.Writer) ([]tui.Source, error) {
		if flagNoLLM {
			return nil, errors.New("--no-llm está activo")
		}
		settings, err := llm.Resolve(cfg.LLM)
		if err != nil {
			return nil, err
		}
		matches, err := ix.Search(ctx, lang, question, 20)
		if err != nil {
			return nil, err
		}
		if len(matches) == 0 {
			return nil, fmt.Errorf("no encontré documentación para %q", question)
		}
		chunks := buildChunks(matches, 6, 12000)
		if len(chunks) == 0 {
			return nil, errors.New("no hay fragmentos suficientes para responder")
		}

		client := llm.New(settings)
		answer, err := client.AnswerStream(ctx, question, chunks, resolveAnswerLang(cfg, question), w)
		if err != nil {
			return nil, err
		}

		cited := map[int]bool{}
		for _, n := range answer.Citations {
			cited[n] = true
		}
		var sources []tui.Source
		for _, c := range chunks {
			if len(cited) > 0 && !cited[c.N] {
				continue
			}
			sources = append(sources, tui.Source{N: c.N, Symbol: c.Symbol, Heading: c.Heading, URL: c.URL})
		}
		return sources, nil
	}
}
