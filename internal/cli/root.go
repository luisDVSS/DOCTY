package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/luisdvss/docty/internal/config"
	"github.com/luisdvss/docty/internal/source"
	"github.com/spf13/cobra"
)

// ExitError carries a process exit code through cobra.
type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string { return e.Err.Error() }
func (e *ExitError) Unwrap() error { return e.Err }

func exitWith(code int, format string, args ...any) error {
	return &ExitError{Code: code, Err: fmt.Errorf(format, args...)}
}

var (
	flagJSON       bool
	flagNoColor    bool
	flagConfig     string
	flagLang       string
	flagVerbose    bool
	flagDebug      bool
	flagNoPager    bool
	flagNoLLM      bool
	flagRequireLLM bool
	flagSources    bool
	flagBrief      bool
	flagSimple     bool
	flagRefresh    bool
	flagStream     string
	flagWidth      int
)

// Execute builds the command tree and returns the process exit code.
func Execute() int {
	root := NewRoot()
	if err := root.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		var ee *ExitError
		if errors.As(err, &ee) {
			return ee.Code
		}
		return 2
	}
	return 0
}

// NewRoot assembles the CLI.
func NewRoot() *cobra.Command {
	root := &cobra.Command{
		Use:   "docty",
		Short: "Documentación de programación desde la terminal",
		Long: `Docty consulta documentación de lenguajes de programación desde la
terminal, por símbolo o en lenguaje natural.

Ejemplos:
  docty js Array.prototype.map       consulta un símbolo
  docty -s js Array.prototype.map    consulta compacta
  docty js map                       desambigua por nombre corto
  docty js "copiar un objeto"        responde con el LLM (o muestra fragmentos)
  docty ask js "cómo copio un objeto" pregunta explícitamente
  docty update js                    descarga el snapshot y construye el índice
  docty get js Object.assign         fuerza la búsqueda exacta
  docty index js --from ./mdn        indexa un checkout local
  docty auth login                   guarda la API key en el keyring
  docty config                       muestra la configuración y su origen
  docty cache                        revisa el tamaño de la caché
  docty doctor                       revisa el estado de la instalación`,
		SilenceErrors:     true,
		SilenceUsage:      true,
		Args:              cobra.ArbitraryArgs,
		ValidArgsFunction: completeQueryArgs,
		RunE:              runQuery,
	}

	root.PersistentFlags().BoolVar(&flagJSON, "json", false, "salida JSON para scripts")
	root.PersistentFlags().BoolVar(&flagNoColor, "no-color", false, "desactiva los estilos ANSI (mantiene el renderizado)")
	root.PersistentFlags().StringVar(&flagConfig, "config", "", "ruta alternativa a config.toml")
	root.PersistentFlags().StringVar(&flagLang, "lang", "", "lenguaje por defecto (ej. js)")
	root.PersistentFlags().BoolVarP(&flagVerbose, "verbose", "v", false, "diagnóstico en stderr")
	root.PersistentFlags().BoolVar(&flagDebug, "debug", false, "traza de recuperación en stderr")
	root.PersistentFlags().BoolVar(&flagNoPager, "no-pager", false, "no usar paginador")
	root.PersistentFlags().BoolVar(&flagNoLLM, "no-llm", false, "no sintetizar respuestas; solo fragmentos")
	root.PersistentFlags().BoolVar(&flagRequireLLM, "require-llm", false, "falla si el LLM no está disponible")
	root.PersistentFlags().BoolVar(&flagSources, "sources", false, "muestra los fragmentos enviados al modelo")
	root.PersistentFlags().BoolVar(&flagBrief, "brief", false, "solo la respuesta, sin fuentes")
	root.PersistentFlags().BoolVarP(&flagSimple, "simple", "s", false, "salida compacta para consultas y respuestas")
	root.PersistentFlags().BoolVar(&flagRefresh, "refresh", false, "ignora la caché de respuestas")
	root.PersistentFlags().StringVar(&flagStream, "stream", "auto", "streaming del LLM: auto, always, never")
	root.PersistentFlags().IntVar(&flagWidth, "width", 0, "ancho de la salida TTY (0 = detectar automáticamente)")

	getCmd := newGetCmd()
	getCmd.ValidArgsFunction = completeQueryArgs
	searchCmd := newSearchCmd()
	searchCmd.ValidArgsFunction = completeQueryArgs
	tuiCmd := newTUICmd()
	tuiCmd.ValidArgsFunction = completeQueryArgs

	root.AddCommand(newVersionCmd())
	root.AddCommand(newDoctorCmd())
	root.AddCommand(newIngestCmd())
	root.AddCommand(newIndexCmd())
	root.AddCommand(newUpdateCmd())
	root.AddCommand(getCmd)
	root.AddCommand(searchCmd)
	root.AddCommand(newAskCmd())
	root.AddCommand(newListCmd())
	root.AddCommand(newSourcesCmd())
	root.AddCommand(newAuthCmd())
	root.AddCommand(newConfigCmd())
	root.AddCommand(newCacheCmd())
	root.AddCommand(newExplainCmd())
	root.AddCommand(newCompletionCmd())
	root.AddCommand(tuiCmd)
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetUsageTemplate(spanishUsageTemplate)
	wrapJSONErrors(root)
	return root
}

const spanishUsageTemplate = `Uso:{{if .Runnable}}
  {{.UseLine}}{{end}}{{if .HasAvailableSubCommands}}
  {{.CommandPath}} [comando]{{end}}{{if gt (len .Aliases) 0}}

Alias:
  {{.NameAndAliases}}{{end}}{{if .HasExample}}

Ejemplos:
{{.Example}}{{end}}{{if .HasAvailableSubCommands}}{{$cmds := .Commands}}{{if eq (len .Groups) 0}}

Comandos disponibles:{{range $cmds}}{{if (or .IsAvailableCommand (eq .Name "help"))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{else}}{{range $group := .Groups}}

{{.Title}}{{range $cmds}}{{if (and (eq .GroupID $group.ID) (or .IsAvailableCommand (eq .Name "help")))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{end}}{{if not .AllChildCommandsHaveGroup}}

Otros comandos:{{range $cmds}}{{if (and (eq .GroupID "") (or .IsAvailableCommand (eq .Name "help")))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{end}}{{end}}{{end}}{{if .HasAvailableLocalFlags}}

Flags:
{{.LocalFlags.FlagUsages | trimTrailingWhitespaces}}{{end}}{{if .HasAvailableInheritedFlags}}

Flags globales:
{{.InheritedFlags.FlagUsages | trimTrailingWhitespaces}}{{end}}{{if .HasHelpSubCommands}}

Temas adicionales:{{range .Commands}}{{if .IsAdditionalHelpTopicCommand}}
  {{rpad .CommandPath .CommandPathPadding}} {{.Short}}{{end}}{{end}}{{end}}{{if .HasAvailableSubCommands}}

Usa "{{.CommandPath}} [comando] --help" para más información sobre un comando.{{end}}
`

func completeQueryArgs(_ *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	lang := "js"
	if cfg, err := config.Load(); err == nil && cfg.DefaultLang != "" {
		lang = cfg.DefaultLang
	}
	if flagLang != "" {
		lang = flagLang
	}

	var out []string
	if len(args) == 0 {
		for _, m := range source.All() {
			if strings.HasPrefix(strings.ToLower(m.ID), strings.ToLower(toComplete)) {
				out = append(out, m.ID)
			}
		}
	} else if _, ok := source.Get(args[0]); ok && len(args) == 1 {
		lang = args[0]
	} else {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	ix, err := openIndex(lang)
	if err != nil {
		return out, cobra.ShellCompDirectiveNoFileComp
	}
	defer ix.Close()

	symbols, err := ix.Symbols(context.Background(), lang)
	if err != nil {
		return out, cobra.ShellCompDirectiveNoFileComp
	}
	prefix := strings.ToLower(toComplete)
	for _, s := range symbols {
		if prefix == "" || strings.HasPrefix(strings.ToLower(s), prefix) {
			out = append(out, s)
			if len(out) >= 100 {
				break
			}
		}
	}
	return out, cobra.ShellCompDirectiveNoFileComp
}

// applyConfigFlag points the config loader at an explicit file.
func applyConfigFlag() error {
	if flagConfig == "" {
		return nil
	}
	if _, err := os.Stat(flagConfig); err != nil {
		return exitWith(2, "no se pudo leer %s: %v", flagConfig, err)
	}
	return applyConfigFlagAllowMissing()
}

// applyConfigFlagAllowMissing points the config loader at an explicit file
// without requiring it to exist yet.
func applyConfigFlagAllowMissing() error {
	if flagConfig == "" {
		return nil
	}
	if err := os.Setenv("DOCTY_CONFIG", flagConfig); err != nil {
		return exitWith(2, "no se pudo usar %s: %v", flagConfig, err)
	}
	return nil
}

func wrapJSONErrors(cmd *cobra.Command) {
	if cmd.RunE != nil {
		run := cmd.RunE
		cmd.RunE = func(c *cobra.Command, args []string) error {
			err := run(c, args)
			if err != nil && flagJSON {
				code, exit := jsonErrorFor(err)
				writeJSONError(c.OutOrStdout(), code, err.Error(), exit)
			}
			return err
		}
	}
	for _, child := range cmd.Commands() {
		wrapJSONErrors(child)
	}
}

func jsonErrorFor(err error) (string, int) {
	var ee *ExitError
	if errors.As(err, &ee) {
		switch ee.Code {
		case 1:
			return "no_results", 1
		case 2:
			return "usage", 2
		case 3:
			return "source", 3
		case 4:
			return "llm_required", 4
		case 130:
			return "interrupted", 130
		}
		return "error", ee.Code
	}
	return "error", 2
}
