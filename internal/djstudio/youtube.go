package djstudio

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	youtubeAuthEndpoint   = "https://accounts.google.com/o/oauth2/v2/auth"
	youtubeTokenEndpoint  = "https://oauth2.googleapis.com/token"
	youtubeUploadEndpoint = "https://www.googleapis.com/upload/youtube/v3/videos"
	youtubeUploadScope    = "https://www.googleapis.com/auth/youtube.upload"
)

// YouTubeConfig stores OAuth2 client credentials and cached tokens for channel publishing.
type YouTubeConfig struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RefreshToken string `json:"refresh_token"`
	AccessToken  string `json:"access_token,omitempty"`
	ExpiryUnix   int64  `json:"expiry_unix,omitempty"`
	ChannelTitle string `json:"channel_title,omitempty"`
}

// YouTubeClient handles OAuth2 authorization and resumable YouTube Data API v3 uploads.
type YouTubeClient struct {
	mu             sync.Mutex
	configPath     string
	authEndpoint   string
	tokenEndpoint  string
	uploadEndpoint string
	httpClient     *http.Client
}

// NewYouTubeClient initializes a YouTubeClient storing credentials in configPath.
func NewYouTubeClient(configPath string) *YouTubeClient {
	if strings.TrimSpace(configPath) == "" {
		home, _ := os.UserHomeDir()
		configPath = filepath.Join(home, ".config", "pixel_dj", "youtube_oauth.json")
	}
	return &YouTubeClient{
		configPath:     filepath.Clean(configPath),
		authEndpoint:   youtubeAuthEndpoint,
		tokenEndpoint:  youtubeTokenEndpoint,
		uploadEndpoint: youtubeUploadEndpoint,
		httpClient:     &http.Client{Timeout: 30 * time.Minute},
	}
}

func (y *YouTubeClient) loadConfig() YouTubeConfig {
	var cfg YouTubeConfig
	data, err := os.ReadFile(y.configPath)
	if err == nil {
		_ = json.Unmarshal(data, &cfg)
	}
	if cfg.ClientID == "" {
		cfg.ClientID = strings.TrimSpace(os.Getenv("PIXEL_YOUTUBE_CLIENT_ID"))
	}
	if cfg.ClientSecret == "" {
		cfg.ClientSecret = strings.TrimSpace(os.Getenv("PIXEL_YOUTUBE_CLIENT_SECRET"))
	}
	return cfg
}

func (y *YouTubeClient) saveConfig(cfg YouTubeConfig) error {
	_ = os.MkdirAll(filepath.Dir(y.configPath), 0700)
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(y.configPath, data, 0600)
}

// Status returns whether OAuth client credentials and refresh token are configured.
func (y *YouTubeClient) Status() map[string]any {
	y.mu.Lock()
	defer y.mu.Unlock()
	cfg := y.loadConfig()
	return map[string]any{
		"has_client_creds": cfg.ClientID != "" && cfg.ClientSecret != "",
		"connected":        cfg.ClientID != "" && cfg.ClientSecret != "" && cfg.RefreshToken != "",
		"client_id":        cfg.ClientID,
		"channel_title":    cfg.ChannelTitle,
	}
}

// SaveClientCredentials updates client_id and client_secret.
func (y *YouTubeClient) SaveClientCredentials(clientID, clientSecret string) error {
	y.mu.Lock()
	defer y.mu.Unlock()
	cfg := y.loadConfig()
	if strings.TrimSpace(clientID) != "" {
		cfg.ClientID = strings.TrimSpace(clientID)
	}
	if strings.TrimSpace(clientSecret) != "" {
		cfg.ClientSecret = strings.TrimSpace(clientSecret)
	}
	if cfg.ClientID == "" || cfg.ClientSecret == "" {
		return fmt.Errorf("client_id et client_secret requis")
	}
	return y.saveConfig(cfg)
}

// BuildAuthURL constructs the Google OAuth2 consent URL.
func (y *YouTubeClient) BuildAuthURL(redirectURI, state string) (string, error) {
	y.mu.Lock()
	cfg := y.loadConfig()
	y.mu.Unlock()
	if cfg.ClientID == "" || cfg.ClientSecret == "" {
		return "", fmt.Errorf("configure d'abord Client ID et Client Secret OAuth2 Google")
	}
	q := url.Values{}
	q.Set("client_id", cfg.ClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("response_type", "code")
	q.Set("scope", youtubeUploadScope)
	q.Set("access_type", "offline")
	q.Set("prompt", "consent")
	if state != "" {
		q.Set("state", state)
	}
	return y.authEndpoint + "?" + q.Encode(), nil
}

// ExchangeAuthCode swaps an authorization code for access + refresh tokens.
func (y *YouTubeClient) ExchangeAuthCode(ctx context.Context, code, redirectURI string) error {
	y.mu.Lock()
	cfg := y.loadConfig()
	y.mu.Unlock()
	if cfg.ClientID == "" || cfg.ClientSecret == "" {
		return fmt.Errorf("identifiants OAuth2 manquants")
	}

	form := url.Values{}
	form.Set("code", strings.TrimSpace(code))
	form.Set("client_id", cfg.ClientID)
	form.Set("client_secret", cfg.ClientSecret)
	form.Set("redirect_uri", redirectURI)
	form.Set("grant_type", "authorization_code")

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, y.tokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := y.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("échange OAuth2 échoué (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tok); err != nil {
		return err
	}
	if tok.AccessToken == "" {
		return fmt.Errorf("access_token absent dans la réponse Google")
	}

	y.mu.Lock()
	defer y.mu.Unlock()
	cfg = y.loadConfig()
	cfg.AccessToken = tok.AccessToken
	if tok.RefreshToken != "" {
		cfg.RefreshToken = tok.RefreshToken
	}
	cfg.ExpiryUnix = time.Now().Unix() + tok.ExpiresIn - 30
	return y.saveConfig(cfg)
}

func (y *YouTubeClient) ensureAccessToken(ctx context.Context) (string, error) {
	y.mu.Lock()
	cfg := y.loadConfig()
	if cfg.AccessToken != "" && time.Now().Unix() < cfg.ExpiryUnix {
		tok := cfg.AccessToken
		y.mu.Unlock()
		return tok, nil
	}
	if cfg.ClientID == "" || cfg.ClientSecret == "" || cfg.RefreshToken == "" {
		y.mu.Unlock()
		return "", fmt.Errorf("chaîne YouTube non connectée (connecte OAuth2 d'abord)")
	}
	clientID := cfg.ClientID
	clientSecret := cfg.ClientSecret
	refreshToken := cfg.RefreshToken
	y.mu.Unlock()

	form := url.Values{}
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	form.Set("refresh_token", refreshToken)
	form.Set("grant_type", "refresh_token")

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, y.tokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := y.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("rafraîchissement token YouTube échoué (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tok); err != nil || tok.AccessToken == "" {
		return "", fmt.Errorf("réponse token invalide")
	}

	y.mu.Lock()
	cfg = y.loadConfig()
	cfg.AccessToken = tok.AccessToken
	cfg.ExpiryUnix = time.Now().Unix() + tok.ExpiresIn - 30
	_ = y.saveConfig(cfg)
	y.mu.Unlock()
	return tok.AccessToken, nil
}

// PublishVideo uploads videoPath to YouTube via the resumable upload protocol and returns (videoID, videoURL).
func (y *YouTubeClient) PublishVideo(
	ctx context.Context,
	videoPath string,
	title string,
	description string,
	privacyStatus string,
	tags []string,
) (string, string, error) {
	accessToken, err := y.ensureAccessToken(ctx)
	if err != nil {
		return "", "", err
	}
	stat, err := os.Stat(videoPath)
	if err != nil {
		return "", "", fmt.Errorf("vidéo introuvable: %w", err)
	}
	priv := strings.ToLower(strings.TrimSpace(privacyStatus))
	if priv != "public" && priv != "unlisted" && priv != "private" {
		priv = "unlisted"
	}
	if len(tags) == 0 {
		tags = []string{"DJ Mix", "Pixel", "80s", "Remix"}
	}

	snippet := map[string]any{
		"snippet": map[string]any{
			"title":       strings.TrimSpace(title),
			"description": description,
			"tags":        tags,
			"categoryId":  "10", // Music
		},
		"status": map[string]any{
			"privacyStatus":           priv,
			"selfDeclaredMadeForKids": false,
		},
	}
	metaJSON, _ := json.Marshal(snippet)

	initURL := y.uploadEndpoint + "?uploadType=resumable&part=snippet,status"
	initReq, err := http.NewRequestWithContext(ctx, http.MethodPost, initURL, bytes.NewReader(metaJSON))
	if err != nil {
		return "", "", err
	}
	initReq.Header.Set("Authorization", "Bearer "+accessToken)
	initReq.Header.Set("Content-Type", "application/json; charset=UTF-8")
	initReq.Header.Set("X-Upload-Content-Length", fmt.Sprintf("%d", stat.Size()))
	initReq.Header.Set("X-Upload-Content-Type", "video/mp4")

	initResp, err := y.httpClient.Do(initReq)
	if err != nil {
		return "", "", err
	}
	defer initResp.Body.Close()
	if initResp.StatusCode < 200 || initResp.StatusCode >= 300 {
		b, _ := io.ReadAll(initResp.Body)
		return "", "", fmt.Errorf("initialisation upload YouTube refusée (%d): %s", initResp.StatusCode, strings.TrimSpace(string(b)))
	}

	uploadURI := strings.TrimSpace(initResp.Header.Get("Location"))
	if uploadURI == "" {
		return "", "", fmt.Errorf("en-tête Location manquant pour l'upload YouTube")
	}

	f, err := os.Open(videoPath)
	if err != nil {
		return "", "", err
	}
	defer f.Close()

	upReq, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURI, f)
	if err != nil {
		return "", "", err
	}
	upReq.ContentLength = stat.Size()
	upReq.Header.Set("Authorization", "Bearer "+accessToken)
	upReq.Header.Set("Content-Type", "video/mp4")

	upResp, err := y.httpClient.Do(upReq)
	if err != nil {
		return "", "", err
	}
	defer upResp.Body.Close()
	upBody, _ := io.ReadAll(upResp.Body)
	if upResp.StatusCode < 200 || upResp.StatusCode >= 300 {
		return "", "", fmt.Errorf("upload vidéo YouTube échoué (%d): %s", upResp.StatusCode, strings.TrimSpace(string(upBody)))
	}

	var res struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(upBody, &res); err != nil || res.ID == "" {
		return "", "", fmt.Errorf("réponse YouTube sans video id")
	}
	return res.ID, "https://www.youtube.com/watch?v=" + res.ID, nil
}
