package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const defaultAPIURL = "https://lumo.proton.me/api"

func main() {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "login" {
		runLoginCmd(args[1:])
		return
	}
	if len(args) > 0 && args[0] == "logout" {
		runLogout(args[1:])
		return
	}
	if len(args) > 0 && args[0] == "status" {
		runStatus(args[1:])
		return
	}
	if len(args) > 0 && args[0] == "autostart" {
		runAutoStart()
		return
	}
	if len(args) > 0 && args[0] == "serve" {
		args = args[1:]

		runServe(args)
		return
	}

	fmt.Print(`Usage: lumo-code-for-all <command>

Commands:
  login      Sign in to Proton and save the session
  logout     Remove the saved session
  status     Show whether the server is running and session info
  autostart  Set up lumo-code-for-all to start in the background with your coding agent
  serve      Start the OpenAI-compatible server (requires prior login)
`)
}

func runLogout(args []string) {
	fs := flag.NewFlagSet("logout", flag.ExitOnError)
	credsPath := fs.String("credentials", defaultCredentialsPath(), "session file to remove")
	fs.Parse(args)

	if err := os.Remove(*credsPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Printf("Not signed in (%s does not exist)\n", *credsPath)
		} else {
			log.Fatalf("logout failed: %v", err)
		}
		return
	}
	fmt.Printf("Signed out. Removed %s\n", *credsPath)
}

func runStatus(args []string) {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:11434", "address the server listens on")
	credsPath := fs.String("credentials", defaultCredentialsPath(), "session file")
	fs.Parse(args)

	resp, err := http.Get(fmt.Sprintf("http://%s/health", *listen))
	if err != nil {
		fmt.Println("Server: not running")
	} else {
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if err != nil || resp.StatusCode != http.StatusOK {
			fmt.Printf("Server: unhealthy (HTTP %s)\n", resp.Status)
		} else {
			fmt.Printf("Server: running on http://%s/v1\n", *listen)
			var health struct {
				RemainingLimits any `json:"remaining_limits"`
			}
			if json.Unmarshal(body, &health) == nil && health.RemainingLimits != nil {
				if b, err := json.Marshal(health.RemainingLimits); err == nil {
					fmt.Printf("Remaining limits: %s\n", b)
				}
			} else {
				fmt.Println("Remaining limits: unknown (no request made since startup)")
			}
		}
	}

	if _, err := loadSession(*credsPath); err != nil {
		fmt.Printf("Session: not usable (%s)\n", err)
	} else {
		fmt.Printf("Session: signed in (%s)\n", *credsPath)
	}
}

func runLoginCmd(args []string) {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	apiURL := fs.String("api-url", defaultAPIURL, "Proton API root")
	clientID := fs.String("client-id", "linux-lumo", "Proton client ID used for the forked session")
	appVersion := fs.String("app-version", "0.5.12", "app version sent as x-pm-appversion")
	noBrowser := fs.Bool("no-browser", false, "print the sign-in URL instead of opening a browser")
	timeout := fs.Duration("timeout", 10*time.Minute, "how long to wait for the browser sign-in")
	credsPath := fs.String("credentials", defaultCredentialsPath(), "where to store the session")
	fs.Parse(args)

	log.SetFlags(log.Ltime)

	sess, err := runLogin(context.Background(), *apiURL, *clientID, *appVersion, 2*time.Second, *timeout, func(url string) {
		if *noBrowser {
			fmt.Println("Open this URL in a browser and sign in:")
			fmt.Println(url)
			return
		}
		fmt.Println("Opening the browser to sign in; if nothing opens, use this URL:")
		fmt.Println(url)
		openBrowser(url)
	}, log.Printf)
	if err != nil {
		log.Fatalf("login failed: %v", err)
	}
	if err := saveSession(*credsPath, &sess); err != nil {
		log.Fatalf("could not save the session: %v", err)
	}
	fmt.Printf("Signed in. Session saved to %s\n", *credsPath)
}

func runAutoStart() {
	const profileInstall string = `# lumo-code-for-all (Fixes bugs on login shells like tmux)
	if [ -n "$BASH_VERSION" ] && [ -f ~/.bashrc ]; then
		. ~/.bashrc
	fi
	`

	execPath, err := os.Executable()
	if err != nil {
		log.Fatal(err)
	}
	const bashRcInstall string = "%[1]v() {\n\tif [ $# -eq 0 ]; then\n\t\t%[2]v serve >/tmp/lumo-code-for-all.log 2>&1 &\n\tfi\n\tcommand %[1]v \"$@\"\n}\n"

	var selectedInput string

	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatal(err)
	}
	bashrcPath := filepath.Join(home, ".bashrc")
	profilePath := filepath.Join(home, ".profile")
	modelsPath := filepath.Join(home, ".pi", "agent", "models.json")

	fmt.Println("This will make it so lumo-code-for-all starts in the background when you start your coding agent through terminal")
	fmt.Println("Currently supported: Lumo Code, Pi Coding Agent")
	fmt.Println("Unsupported coding agents will work too although they are untested and might not be set up fully.")
	fmt.Printf("\nWhich command should it affect (lumo, pi): ")

	fmt.Scanln(&selectedInput)

	switch selectedInput {
	case "lumo":
		if err := appendFile(bashrcPath, fmt.Sprintf(bashRcInstall, selectedInput, execPath)); err != nil {
			log.Fatal(err)
		}
		fmt.Println(`
Changes applied. ***IMPORTANT***: Make sure to select "Use your own API key" and "ollama" as your provider`)
	case "pi":
		if err := appendFile(bashrcPath, fmt.Sprintf(bashRcInstall, selectedInput, execPath)); err != nil {
			log.Fatal(err)
		}
		if err := ensureModelsJSON(modelsPath); err != nil {
			log.Fatal(err)
		}

		fmt.Println("Changes applied. In your models.json you might have to change your token max output depending on what plan you have.")
	default:
		if err := appendFile(bashrcPath, fmt.Sprintf(bashRcInstall, selectedInput, execPath)); err != nil {
			log.Fatal(err)
		}
		if err := ensureModelsJSON(modelsPath); err != nil {
			log.Fatal(err)
		}

		fmt.Println("Unsupported coding agent. Will still be applied but is untested.")
	}

	fmt.Println(`
***WARNING***
lumo-code-for-all will now run on port 11434. All Lumo models will be accsesible WITHOUT AN API KEY. Make sure you are running this on a trusted network.

If you want to run lumo-code-for-all with an API key use "lumo-code-for-all serve -api-key KEY_HERE"
	`)


	if err := appendFile(profilePath, profileInstall); err != nil {
		log.Fatal(err)
	}

}

func appendFile(path, content string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(content)
	return err
}

func ensureModelsJSON(path string) error {
	const modelsJSON = `{
		"$schema": "https://pi.dev/schemas/models.schema.json",
		"providers": {
			"lumo--code-for-all": {
				"name": "Lumo(-code-for-all)",
				"baseUrl": "http://127.0.0.1:11434/v1",
				"api": "openai-completions",
				"apiKey": "none",
				"models": [
					{
						"id": "lumo-lite",
						"name": "Lumo(-code-for-all) Lite ",
						"reasoning": true,
						"input": ["text", "image"],
						"contextWindow": 128000,
						"maxTokens": 16384,
						"cost": { "input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0 }
					},
					{
						"id": "lumo-max",
						"name": "Lumo(-code-for-all) Max",
						"reasoning": true,
						"input": ["text", "image"],
						"contextWindow": 128000,
						"maxTokens": 16384,
						"cost": { "input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0 }
					},
					{
						"id": "apertus-15",
						"name": "Apertus 1.5 (Lumo-code-for-all)",
						"input": ["text"],
						"contextWindow": 128000,
						"maxTokens": 16384,
						"cost": { "input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0 }
					}
				]
			}
		}
	}
	`

	var defaults struct {
		Providers map[string]json.RawMessage `json:"providers"`
	}

	if err := json.Unmarshal([]byte(modelsJSON), &defaults); err != nil {
		return err
	}

	provider, ok := defaults.Providers["lumo--code-for-all"]
	if !ok {
		return errors.New("default provider missing from built-in modelsJSON")
	}

	var doc struct {
		Schema    string                     `json:"$schema"`
		Providers map[string]json.RawMessage `json:"providers"`
	}

	doc.Providers = map[string]json.RawMessage{}

	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &doc); err != nil {
			return fmt.Errorf("parsing %s: %w", path, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	doc.Providers["lumo--code-for-all"] = provider

	out, err := json.MarshalIndent(doc, "", "  ")

	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}

	return os.WriteFile(path, append(out, '\n'), 0644)
}

func runServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:11434", "address to listen on")
	baseURL := fs.String("base-url", "https://lumo.proton.me/api/ai/v1", "Lumo chat-completions root")
	apiURL := fs.String("api-url", "", "Proton API root for auth (default: the base URL with /ai/v1 stripped, else https://lumo.proton.me/api)")
	apiKey := fs.String("api-key", "", "require this Bearer token from local clients (any non-empty token accepted when unset)")
	clientType := fs.String("client-type", "lumo_desktop", "lumo.client_type sent upstream (lumo_desktop or lumo_code)")
	credsPath := fs.String("credentials", defaultCredentialsPath(), "session file")
	fs.Parse(args)

	log.SetFlags(log.Ltime)

	sess, err := loadSession(*credsPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			log.Fatalf("not signed in: %s does not exist; run `lumo-code-for-all login` first", *credsPath)
		}
		log.Fatalf("no usable session: %v", err)
	}

	if *apiURL == "" {
		*apiURL = deriveAPIURL(*baseURL)
	}
	auth := NewAuth(*sess, *credsPath, *apiURL)
	srv := &server{
		up:         newUpstream(*baseURL, auth),
		localKey:   strings.TrimPrefix(*apiKey, "Bearer "),
		clientType: *clientType,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", srv.handleModels)
	mux.HandleFunc("/v1/chat/completions", srv.handleChatCompletions)
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(srv.health())
	})

	httpSrv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	log.Printf("lumo-code-for-all listening on http://%s/v1 (client_type=%s)", *listen, *clientType)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		httpSrv.Shutdown(ctx)
	}()

	if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("serve: %v", err)
	}
}

func defaultCredentialsPath() string {
	if p := os.Getenv("LUMO_OPENAI_CREDENTIALS"); p != "" {
		return p
	}
	if dir, err := os.UserConfigDir(); err == nil {
		return filepath.Join(dir, "lumo-code-for-all", "credentials.json")
	}
	return filepath.Join(os.TempDir(), "lumo-code-for-all-credentials.json")
}

func openBrowser(url string) {
	cmd := exec.Command("xdg-open", url)
	if err := cmd.Start(); err != nil {
		log.Printf("could not open a browser: %v", err)
	}
	go cmd.Wait()
}

func deriveAPIURL(baseURL string) string {
	const suffix = "/ai/v1"
	if trimmed := strings.TrimSuffix(strings.TrimRight(baseURL, "/"), suffix); trimmed != baseURL {
		return strings.TrimRight(trimmed, "/")
	}
	return defaultAPIURL
}
