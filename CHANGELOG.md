# Changelog

Todos los cambios notables de este proyecto se documentan en este archivo.

El formato sigue [Keep a Changelog](https://keepachangelog.com/es-ES/1.1.0/) y el versionado sigue [Semantic Versioning](https://semver.org/lang/es/).

## [Unreleased]

### Añadido
- TUI interactiva (`docty tui`) con búsqueda en vivo, vista previa renderizada, foco por panel (`tab`/`shift+tab`), scroll completo y consultas al LLM en streaming.
- Renderizado Markdown en terminal (`internal/mdrender`) con ajuste al ancho, tablas GFM, bloques de código, listas con sangría francesa y soporte para `--no-color`.
- Modo compacto (`--simple` / `-s`) y configuración `auto_ask`.
- Comando `docty explain` para inspeccionar cómo se interpreta, expande y puntúa una consulta.
- Flag global `--debug` para trazar la recuperación en `stderr`.
- Comando `docty completion <bash|zsh|fish|powershell>` para autocompletado de shell.
- Validación del modelo configurado en `docty doctor --online` contra `/models`.
- Consultas golden de búsqueda y benchmarks en `internal/index` y `internal/search`.
- Flujos de CI/CD en GitHub Actions, configuración de GoReleaser y licencia MIT.

### Cambiado
- Clave de caché de respuestas LLM (`v2`) incluye `temperature` y `max_tokens`.
- Esquema de índice actualizado a v3 eliminando la tabla `examples` sin uso.

### Corregido
- Limpieza automática de archivos `.tmp` si falla la construcción del índice SQLite.

## [0.1.0] - 2026-10-29

### Añadido
- Ingesta de documentación MDN de JavaScript con expansión de macros y chunking por secciones.
- Índice local SQLite + FTS5 con lookup exacto, alias de prototipo, desambiguación, sugerencias y glosario ES→EN.
- Síntesis opcional con LLM (Groq, OpenRouter y endpoints OpenAI-compatible) con streaming, caché local, citas verificadas y fallback sin API key.
- Gestión de credenciales en keyring (`docty auth`), configuración (`docty config`), caché (`docty cache`) y diagnóstico (`docty doctor`).
- Contrato `--json` versionado (`schema_version: 1`).
