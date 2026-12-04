package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"

	"kalshi-claude-bot/internal/config"
	"kalshi-claude-bot/internal/forecaster"
)

type envVar struct{ key, value string }

func readSecret() (string, error) {
	secret, err := term.ReadPassword(int(os.Stdin.Fd()))
	return string(secret), err
}

// setupModel asks which model API to use, saves the answers to envFile, and
// sets them in the environment for this run. The key is read through secret
// so it is not echoed to the terminal.
func setupModel(in io.Reader, out io.Writer, secret func() (string, error), envFile string) error {
	vars, err := askModel(bufio.NewReader(in), out, secret)
	if err != nil {
		return err
	}
	if err := appendEnv(envFile, vars); err != nil {
		return err
	}
	for _, v := range vars {
		if err := os.Setenv(v.key, v.value); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "Saved to %s.\n\n", envFile)
	return nil
}

func askModel(in *bufio.Reader, out io.Writer, secret func() (string, error)) ([]envVar, error) {
	ask := func(question, fallback string) (string, error) {
		if fallback != "" {
			question += " [" + fallback + "]"
		}
		fmt.Fprint(out, question+": ")
		line, err := in.ReadString('\n')
		if err != nil && (err != io.EOF || line == "") {
			return "", err
		}
		if line = strings.TrimSpace(line); line == "" {
			line = fallback
		}
		return line, nil
	}

	fmt.Fprintln(out, "No model API is configured yet. Which one should forecasts use?")
	fmt.Fprintln(out, "  1) Anthropic (Claude, with web search)")
	fmt.Fprintln(out, "  2) An OpenAI-compatible API (OpenAI, OpenRouter, Groq, Ollama, ...; no web search)")
	choice, err := ask("Choice", "1")
	if err != nil {
		return nil, err
	}

	var vars []envVar
	switch choice {
	case "1":
		vars = append(vars, envVar{"AI_PROVIDER", config.ProviderAnthropic})
		model, err := ask("Model ID", forecaster.DefaultModel)
		if err != nil {
			return nil, err
		}
		vars = append(vars, envVar{"AI_MODEL", model})
	case "2":
		vars = append(vars, envVar{"AI_PROVIDER", config.ProviderOpenAI})
		baseURL, err := ask("API base URL", forecaster.DefaultOpenAIBaseURL)
		if err != nil {
			return nil, err
		}
		model, err := ask("Model ID", "")
		if err != nil {
			return nil, err
		}
		if model == "" {
			return nil, errors.New("a model ID is required")
		}
		vars = append(vars, envVar{"AI_BASE_URL", baseURL}, envVar{"AI_MODEL", model})
	default:
		return nil, fmt.Errorf("choice %q is not 1 or 2", choice)
	}

	fmt.Fprint(out, "API key (input is hidden; leave empty for a local server that needs none): ")
	key, err := secret()
	fmt.Fprintln(out)
	if err != nil {
		return nil, err
	}
	if key = strings.TrimSpace(key); key != "" {
		vars = append(vars, envVar{"AI_API_KEY", key})
	}
	return vars, nil
}

// appendEnv adds vars to the end of path, creating it readable only by the
// owner because it holds an API key.
func appendEnv(path string, vars []envVar) error {
	existing, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var b strings.Builder
	if len(existing) > 0 && existing[len(existing)-1] != '\n' {
		b.WriteString("\n")
	}
	for _, v := range vars {
		if strings.ContainsAny(v.value, "\n\r\"") {
			return fmt.Errorf("%s must be a single line without double quotes", v.key)
		}
		// Quoted so that LoadDotEnv does not read " #" in a value as the
		// start of a comment.
		fmt.Fprintf(&b, "%s=\"%s\"\n", v.key, v.value)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(b.String()); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
