package main

import (
	"context"
	"flag"
	"fmt"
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

	"github.com/marce555/pixel/internal/djstudio"
)

func resolvePixelRoot() string {
	exe, err := os.Executable()
	if err == nil {
		dir := filepath.Dir(exe)
		if filepath.Base(dir) == "bin" {
			cand := filepath.Dir(dir)
			if _, statErr := os.Stat(filepath.Join(cand, "web", "dj.html")); statErr == nil {
				return cand
			}
		}
		if _, statErr := os.Stat(filepath.Join(dir, "web", "dj.html")); statErr == nil {
			return dir
		}
	}
	cwd, _ := os.Getwd()
	return cwd
}

func isPixelDJRunning(baseURL string) bool {
	client := &http.Client{Timeout: 800 * time.Millisecond}
	resp, err := client.Get(strings.TrimRight(baseURL, "/") + "/api/dj/folders")
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func buildStandaloneMux(musicDir string) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.Dir("./web")))

	djHandler := djstudio.NewHandler(musicDir, "", "", "pixel_logo.jpg")
	djHandler.SetAutoMixLauncher(func(query string) (string, error) {
		pyBin := filepath.Join("skills", "openaudio_dj_mix", "venv", "bin", "python")
		if _, err := os.Stat(pyBin); err != nil {
			pyBin = "python3"
		}
		cmd := exec.Command(pyBin, filepath.Join("skills", "openaudio_dj_mix", "run.py"), query)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("échec lancement OpenAudio: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		return "Mix automatique OpenAudio démarré.", nil
	})
	djHandler.RegisterRoutes(mux)
	return mux
}

func launchDesktopWindow(djURL string) (*exec.Cmd, error) {
	profileDir := ""
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		profileDir = filepath.Join(home, ".config", "pixel-dj-chromium")
		_ = os.MkdirAll(profileDir, 0755)
	}
	for _, bin := range []string{"chromium", "google-chrome", "chromium-browser", "brave"} {
		if path, err := exec.LookPath(bin); err == nil {
			args := []string{}
			if profileDir != "" {
				args = append(args, "--user-data-dir="+profileDir)
			}
			args = append(args,
				"--app="+djURL,
				"--class=PixelMixGUI",
				"--start-fullscreen",
				"--start-maximized",
				"--autoplay-policy=no-user-gesture-required",
			)
			cmd := exec.Command(path, args...)
			if err := cmd.Start(); err == nil {
				return cmd, nil
			}
		}
	}
	for _, fallback := range []string{"firefox", "xdg-open"} {
		if path, err := exec.LookPath(fallback); err == nil {
			cmd := exec.Command(path, djURL)
			if err := cmd.Start(); err == nil {
				return cmd, nil
			}
		}
	}
	return nil, fmt.Errorf("aucun navigateur/WebView trouvé pour ouvrir %s", djURL)
}

func main() {
	port := flag.Int("port", 8095, "Port local pour le mode standalone de mix_gui")
	standalone := flag.Bool("standalone", false, "Forcer le serveur autonome DJ même si Pixel tourne sur :8080")
	headless := flag.Bool("headless", false, "Démarrer sans ouvrir la fenêtre graphique")
	flag.Parse()

	root := resolvePixelRoot()
	_ = os.Chdir(root)

	if !*standalone && isPixelDJRunning("http://127.0.0.1:8080") {
		djURL := "http://127.0.0.1:8080/dj"
		fmt.Printf("[mix_gui] Pixel actif sur :8080 -> ouverture de %s\n", djURL)
		if !*headless {
			cmd, err := launchDesktopWindow(djURL)
			if err != nil {
				log.Fatalf("[mix_gui] %v", err)
			}
			_ = cmd.Wait()
		}
		return
	}

	addr := fmt.Sprintf("127.0.0.1:%d", *port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		// Fall back to an ephemeral port if :8095 is already bound
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			log.Fatalf("[mix_gui] Impossible d'écouter en local : %v", err)
		}
		addr = ln.Addr().String()
	}

	srv := &http.Server{Handler: buildStandaloneMux("")}
	go func() {
		fmt.Printf("[mix_gui] Serveur DJ Studio autonome prêt sur http://%s/dj\n", addr)
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Fatalf("[mix_gui] Erreur serveur : %v", err)
		}
	}()

	djURL := fmt.Sprintf("http://%s/dj", addr)
	var winCmd *exec.Cmd
	if !*headless {
		time.Sleep(150 * time.Millisecond)
		winCmd, err = launchDesktopWindow(djURL)
		if err != nil {
			log.Printf("[mix_gui] Avertissement fenêtre : %v", err)
		}
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	if winCmd != nil {
		doneCh := make(chan error, 1)
		go func() { doneCh <- winCmd.Wait() }()
		select {
		case <-sigCh:
		case <-doneCh:
		}
	} else {
		<-sigCh
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}
