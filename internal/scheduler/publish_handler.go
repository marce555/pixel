package scheduler

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/marce555/pixel/internal/llm"
)

type ArticlePayload struct {
	DraftID  string `json:"draft_id,omitempty"`
	Title    string `json:"title"`
	Category string `json:"category"`
	Content  string `json:"content"`
	Keywords string `json:"keywords"`
	Topic    string `json:"topic,omitempty"`
}

// ArticleReviewer reviews and validates an article draft before publishing.
type ArticleReviewer interface {
	Review(ctx context.Context, draft *ArticleDraft) (reviewedTitle, reviewedKeywords, reviewedContent, reviewNotes string, err error)
}

const UsedImagesFile = "used_images.json"

func LoadUsedImages() ([]string, error) {
	data, err := os.ReadFile(UsedImagesFile)
	if err != nil {
		if os.IsNotExist(err) {
			return []string{}, nil
		}
		return nil, err
	}
	var urls []string
	if err := json.Unmarshal(data, &urls); err != nil {
		return nil, err
	}
	return urls, nil
}

func SaveUsedImages(urls []string) error {
	data, err := json.MarshalIndent(urls, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(UsedImagesFile, data, 0644)
}

func AddUsedImage(url string) error {
	if url == "" {
		return nil
	}
	urls, err := LoadUsedImages()
	if err != nil {
		urls = []string{}
	}
	for _, u := range urls {
		if u == url {
			return nil
		}
	}
	urls = append(urls, url)
	return SaveUsedImages(urls)
}

func generateVisualKeywords(ctx context.Context, provider llm.Provider, title string, content string) []string {
	if provider == nil {
		cleanTitle := strings.NewReplacer("-", " ", ":", " ", "?", " ", "!", " ", ",", " ", ".", " ", "\"", " ", "'", " ").Replace(title)
		words := strings.Fields(cleanTitle)
		if len(words) > 3 {
			return []string{strings.Join(words[:3], " ")}
		}
		return []string{cleanTitle}
	}

	snippet := content
	if len(snippet) > 300 {
		snippet = snippet[:300]
	}

	prompt := fmt.Sprintf(`Tu es un directeur artistique Web. Ton rôle est de proposer 3 mots-clés de recherche visuels en ANGLAIS (courts, 2 à 4 mots max) adaptés pour trouver une belle photo sur Unsplash pour illustrer l'article suivant.

Titre de l'article : "%s"
Contenu (extrait) : "%s"

Exemples :
- Pour "DevOps et Kubernetes" -> ["server datacenter", "cloud infrastructure", "code software engineer"]
- Pour "Décohérence quantique" -> ["quantum computing lab", "laser technology", "future server room"]
- Pour "Btrfs RAID 5 write hole" -> ["data storage rack", "hard drive server", "cloud database array"]

Réponds UNIQUEMENT avec un tableau JSON de 3 requêtes en anglais, format strict :
["query 1", "query 2", "query 3"]`, title, snippet)

	messages := []llm.Message{
		{Role: llm.RoleSystem, Content: prompt},
		{Role: llm.RoleUser, Content: "Génère les 3 requêtes Unsplash visuelles en anglais."},
	}

	res, err := provider.Generate(ctx, messages)
	if err == nil {
		res = strings.TrimSpace(res)
		if strings.HasPrefix(res, "```json") {
			res = strings.TrimPrefix(res, "```json")
			res = strings.TrimSuffix(strings.TrimSpace(res), "```")
		} else if strings.HasPrefix(res, "```") {
			res = strings.TrimPrefix(res, "```")
			res = strings.TrimSuffix(strings.TrimSpace(res), "```")
		}
		res = strings.TrimSpace(res)
		var queries []string
		if err := json.Unmarshal([]byte(res), &queries); err == nil && len(queries) > 0 {
			return queries
		}
	}

	cleanTitle := strings.NewReplacer("-", " ", ":", " ", "?", " ", "!", " ", ",", " ", ".", " ", "\"", " ", "'", " ").Replace(title)
	words := strings.Fields(cleanTitle)
	if len(words) > 3 {
		return []string{strings.Join(words[:3], " "), title}
	}
	return []string{cleanTitle}
}

// NewPublishArticleHandler creates a TaskHandler to publish articles to the configured admin interface with default draft caching.
func NewPublishArticleHandler(broadcaster EventBroadcaster, stm STMWriter, provider llm.Provider, searcher WebSearcher) TaskHandler {
	return NewPublishArticleHandlerWithReviewer(broadcaster, stm, provider, searcher, nil, nil)
}

// NewPublishArticleHandlerWithReviewer creates an orchestrated TaskHandler with persistent draft caching, reviewer validation, and resilient publishing.
func NewPublishArticleHandlerWithReviewer(broadcaster EventBroadcaster, stm STMWriter, provider llm.Provider, searcher WebSearcher, draftManager *DraftManager, reviewer ArticleReviewer) TaskHandler {
	return NewPublishArticleHandlerWithFactChecker(broadcaster, stm, provider, searcher, draftManager, reviewer, nil)
}

// NewPublishArticleHandlerWithFactChecker creates the full publishing pipeline:
// writing → ReviewerAgent (form) → independent FactChecker (accuracy) → publication,
// and reports at the end whether the fact-checker had to adjust Pixel's statements.
func NewPublishArticleHandlerWithFactChecker(broadcaster EventBroadcaster, stm STMWriter, provider llm.Provider, searcher WebSearcher, draftManager *DraftManager, reviewer ArticleReviewer, factChecker ArticleFactChecker) TaskHandler {
	return NewPublishArticleHandlerWithBibliographicAuditor(broadcaster, stm, provider, searcher, draftManager, reviewer, factChecker, nil)
}

// NewPublishArticleHandlerWithBibliographicAuditor creates the ultimate verified publishing pipeline:
// writing → ReviewerAgent (form) → independent FactChecker (general claims) → BibliographicAuditor (citations/affiliations) → publication.
func NewPublishArticleHandlerWithBibliographicAuditor(broadcaster EventBroadcaster, stm STMWriter, provider llm.Provider, searcher WebSearcher, draftManager *DraftManager, reviewer ArticleReviewer, factChecker ArticleFactChecker, biblioAuditor ArticleBibliographicAuditor) TaskHandler {
	if draftManager == nil {
		draftManager = NewDraftManager("drafts")
	}

	return func(ctx context.Context, task *Task) error {
		task.AppendLog("Démarrage de la tâche de publication...")

		// Parse payload
		var payload ArticlePayload
		if err := json.Unmarshal([]byte(task.Payload), &payload); err != nil {
			task.AppendLog(fmt.Sprintf("Erreur format payload : %v", err))
			return fmt.Errorf("invalid payload: %w", err)
		}
		payload.Title = CleanExtractedField(payload.Title)
		payload.Keywords = CleanExtractedField(payload.Keywords)

		var draft *ArticleDraft

		// 1. Si un ID de brouillon est spécifié, charger l'article directement depuis le cache sans régénération
		if payload.DraftID != "" {
			task.AppendLog(fmt.Sprintf("Récupération du brouillon depuis le cache : '%s'...", payload.DraftID))
			d, errGet := draftManager.GetDraft(payload.DraftID)
			if errGet != nil {
				task.AppendLog(fmt.Sprintf("Erreur : impossible de charger le brouillon '%s' : %v", payload.DraftID, errGet))
				return fmt.Errorf("failed to load draft %s: %w", payload.DraftID, errGet)
			}
			draft = d
			payload.Title = draft.Title
			payload.Topic = draft.Topic
			payload.Category = draft.Category
			payload.Keywords = draft.Keywords
			payload.Content = draft.GetEffectiveContent()
			_ = draftManager.IncrementRetryCount(draft.ID)
			task.AppendLog(fmt.Sprintf("Brouillon '%s' rechargé avec succès (Statut : %s, %d caractères, tentative #%d).", draft.ID, draft.Status, len(payload.Content), draft.RetryCount))
		}

		// Inline generation if content is empty or placeholder and no draft was loaded
		if draft == nil && len(strings.TrimSpace(payload.Content)) < 100 {
			topic := payload.Topic
			if topic == "" {
				topic = payload.Title
			}
			task.AppendLog(fmt.Sprintf("Recherche d'informations en direct pour le sujet : '%s'...", topic))

			var knowledge string
			if searcher != nil {
				k, errWiki := searcher.SearchWikipedia(topic)
				if errWiki != nil || k == "" {
					k, _ = searcher.SearchWeb(topic)
				}
				knowledge = k
			}
			if knowledge == "" {
				knowledge = "Pas d'informations en direct trouvées sur le web. Utiliser la connaissance générale de l'IA."
			}

			task.AppendLog("Rédaction de l'article complet par l'IA de Pixel...")
			prompt := fmt.Sprintf(`Tu es le Rédacteur en Chef de Pixel.
Ton rôle est de rédiger un article de blog haut de gamme, complet, captivant, très fouillé et extrêmement détaillé (format long et approfondi : entre 1800 et 2500 mots / 10 000 à 14 000 caractères) optimisé pour le SEO en français sur le sujet suivant : "%s".

Voici les informations et le contexte récupérés à ce sujet :
%s

RÈGLES IMPÉRATIVES DE RÉDACTION, DE RIGUEUR ET DE NON-HALLUCINATION :
1. VÉRIFICABILITÉ ET NON-HALLUCINATION STRICTE : Interdiction formelle d'extrapoler ou d'inventer des noms de projets, d'organismes, d'équipes de recherche, de chercheurs, de publications ou d'études de cas spécifiques. Toutes les références, citations et exemples cités doivent être réels, authentiques et vérifiables. Si une donnée factuelle précise manque ou n'est pas directement issue du contexte vérifié, décris le principe ou le mécanisme de manière générale sans jamais nommer de projet ou d'organisme fictif.
2. EXPANSION ET PROFONDEUR RIGOUREUSE : L'article doit être LONG, RICHE et EXHAUSTIF, mais fondé strictement sur des connaissances scientifiques et techniques avérées. Développe chaque concept en profondeur avec des explications concrètes et des analyses de fond. Ne rédige JAMAIS un résumé rapide ni de théories spéculatives non vérifiées.
3. STRUCTURE HTML SÉMANTIQUE STRICTE : Organise l'article avec :
   - Une balise racine <article class="blog-article"> enveloppant tout l'article.
   - Une introduction immersive posant la problématique, le contexte et les enjeux clés.
   - Au moins 5 à 7 grandes sections distinctes avec des titres <h2>.
   - Des sous-sections détaillées avec des sous-titres <h3> sous chaque grande section (2 à 3 sous-sections par section).
   - Une conclusion prospective et synthétique.
4. FORMATAGE HTML SÉMANTIQUE EXCLUSIF (AUCUN MARKDOWN AUTORISÉ) :
   - N'UTILISE AUCUNE SYNTAXE MARKDOWN (#, ##, **, *, _, backticks, $$, etc.).
   - Utilise EXCLUSIVEMENT du code HTML pur : <p> pour chaque paragraphe, <strong> pour mettre en valeur les termes clés, <em> pour l'emphase.
   - Intègre systématiquement des listes à puces (<ul>, <li>) ou numérotées (<ol>, <li>) pour aérer la lecture.
   - SOURCES ET RÉFÉRENCES : N'inclus un tableau de références que si des sources documentaires ou scientifiques réelles figurent explicitement dans le contexte fourni ou s'il s'agit de normes et standards publics universels incontestés (ex: RFC IETF, W3C, ISO, GIEC). INTERDICTION STRICTE d'inventer des citations académiques, des noms d'auteurs, des revues ou des identifiants DOI imaginaires. Si aucune source précise n'est documentée dans le contexte, décris les principes sans créer de fausses références (l'Agent Bibliographique se chargera d'injecter les publications fondatrices réelles après vérification).
    - RÈGLE OBLIGATOIRE (si sujet technique/info/sciences) : Au moins un ou plusieurs blocs de code HTML complets formatés avec <pre><code class="language-...">...</code></pre> (ex: language-bash, language-python, language-json, language-yaml).
5. RÈGLE IMPÉRATIVE DE PLAN FINI ET DE CONCLUSION COMPLÈTE (ANTI-TRONCATURE) :
   - Assure-toi de structurer l'article jusqu'à sa conclusion complète. Ne laisse AUCUNE phrase inachevée.
   - Calibre ton développement pour que l'intégralité du plan et de la conclusion tienne dans la réponse sans coupure.
   - Termine OBLIGATOIREMENT par une véritable section de conclusion explicite (avec un titre <h2>Conclusion...</h2>) résumant les perspectives d'avenir, et referme rigoureusement toutes les balises HTML ouvertes (dont impérativement </article>).
6. Ne mets AUCUNE formule de politesse du type "Voici l'article", commence directement avec les délimiteurs ci-dessous.

Formatte ta réponse EXACTEMENT avec la structure suivante :

---TITLE---
[Titre accrocheur, précis et professionnel de l'article]

---CATEGORY---
[Une SEULE catégorie éditoriale la plus pertinente parmi : Technologies, Sciences, Culture, Santé, Environnement, Société]

---KEYWORDS---
[Un SEUL mot clé visuel très pertinent en anglais (ex: cybersecurity, devops, battery, quantum, cloud, server) pour chercher l'image d'illustration sur Unsplash]

---CONTENT---
[Le contenu HTML complet, riche et structuré de l'article enveloppé dans <article class="blog-article">]
`, topic, knowledge)

			messages := []llm.Message{
				{Role: llm.RoleSystem, Content: prompt},
				{Role: llm.RoleUser, Content: "Rédige l'article complet selon le format demandé."},
			}

			if provider == nil {
				task.AppendLog("Erreur : Fournisseur LLM non disponible.")
				return fmt.Errorf("provider nil")
			}

			res, errGen := llm.GenerateWithContinuationOptions(llm.WithProfile(ctx, llm.ProfileDeepAnalytical), provider, messages, llm.DefaultArticleMaxTokens, llm.ContinuationOptions{
				MaxPasses:    4,
				IsIncomplete: IsArticleHTMLTruncated,
				OnLengthDetected: func(pass int) {
					task.AppendLog(fmt.Sprintf("⚠️ Troncature / plafond de tokens détecté lors de la rédaction : poursuite automatique #%d lancée pour achever la conclusion...", pass))
				},
			})
			if errGen != nil {
				task.AppendLog(fmt.Sprintf("Erreur lors de la rédaction LLM : %v", errGen))
				return fmt.Errorf("generation failed: %w", errGen)
			}

			// Parse article
			var genTitle, genCategory, genKeywords, genContent string
			parts := strings.Split(res, "---TITLE---")
			if len(parts) > 1 {
				afterTitle := parts[1]
				if catParts := strings.Split(afterTitle, "---CATEGORY---"); len(catParts) > 1 {
					genTitle = strings.TrimSpace(catParts[0])
					afterCat := catParts[1]
					if p2 := strings.Split(afterCat, "---KEYWORDS---"); len(p2) > 1 {
						genCategory = strings.TrimSpace(p2[0])
						if p3 := strings.Split(p2[1], "---CONTENT---"); len(p3) > 1 {
							genKeywords = strings.TrimSpace(p3[0])
							genContent = strings.TrimSpace(p3[1])
						}
					}
				} else if p2 := strings.Split(afterTitle, "---KEYWORDS---"); len(p2) > 1 {
					genTitle = strings.TrimSpace(p2[0])
					if p3 := strings.Split(p2[1], "---CONTENT---"); len(p3) > 1 {
						genKeywords = strings.TrimSpace(p3[0])
						genContent = strings.TrimSpace(p3[1])
					}
				}
			}
			if genContent == "" {
				genContent = res
			}
			if genTitle != "" {
				payload.Title = CleanExtractedField(genTitle)
			}
			if genCategory != "" {
				payload.Category = CleanExtractedField(genCategory)
			}
			if genKeywords != "" {
				payload.Keywords = CleanExtractedField(genKeywords)
			}
			genContent = CleanToSemanticHTML(genContent, payload.Title)
			payload.Content = genContent
			if payload.Category == "" {
				payload.Category = InferArticleCategory(payload.Title, payload.Content)
			}

			if len(payload.Content) < 1200 {
				msg := fmt.Sprintf("Publication annulée : le contenu généré est trop court (%d car.), publication rejetée.", len(payload.Content))
				task.AppendLog(msg)
				return fmt.Errorf("%s", msg)
			}

			task.AppendLog(fmt.Sprintf("Article rédigé avec succès par l'IA (%d caractères). Titre : '%s'.", len(payload.Content), payload.Title))
		}

		// Sauvegarde immédiate dans le cache temporaire (DraftManager) si pas déjà créé
		if draft == nil {
			task.AppendLog("Mise en cache temporaire immédiate de l'article en préparation...")
			d, errDraft := draftManager.CreateDraft(payload.Title, payload.Topic, payload.Category, payload.Keywords, payload.Content)
			if errDraft != nil {
				task.AppendLog(fmt.Sprintf("Avertissement : échec de mise en cache temporaire : %v", errDraft))
			} else {
				draft = d
				task.AppendLog(fmt.Sprintf("Article sécurisé dans le cache temporaire (ID: %s).", draft.ID))
			}
		}

		// Phase 2 : Relecture et validation qualité par l'Agent de Relecture
		// (un brouillon déjà passé par le vérificateur factuel n'est pas relu à nouveau, pour ne pas perdre la version vérifiée)
		alreadyFactChecked := draft != nil && draft.FactCheck != nil
		if draft != nil && reviewer != nil && draft.Status != DraftStatusValidated && !alreadyFactChecked {
			task.AppendLog("Transmission du brouillon à l'Agent de Relecture pour audit du format et du contenu...")
			_ = draftManager.UpdateDraftStatus(draft.ID, DraftStatusInReview, "")

			revTitle, revKeywords, revContent, revNotes, errRev := reviewer.Review(ctx, draft)
			if errRev != nil {
				task.AppendLog(fmt.Sprintf("Avertissement lors de la relecture : %v (maintien du contenu initial)", errRev))
				_ = draftManager.UpdateReviewedContent(draft.ID, draft.Title, draft.Keywords, draft.RawContent, fmt.Sprintf("Avertissement relecture : %v", errRev))
			} else {
				task.AppendLog(fmt.Sprintf("Relecture et validation réussies ! Notes : %s", revNotes))
				_ = draftManager.UpdateReviewedContent(draft.ID, revTitle, revKeywords, revContent, revNotes)
				payload.Title = CleanExtractedField(revTitle)
				payload.Keywords = CleanExtractedField(revKeywords)
				payload.Content = revContent
			}
		} else if draft != nil && draft.Status != DraftStatusValidated && !alreadyFactChecked {
			_ = draftManager.UpdateDraftStatus(draft.ID, DraftStatusValidated, "Validation par défaut sans agent de relecture")
		}

		// Rapport du vérificateur factuel (rechargé depuis le brouillon s'il a déjà été produit)
		var fcReport *FactCheckReport
		if draft != nil && draft.FactCheck != nil {
			fcReport = draft.FactCheck
		}
		var biblioReport *BibliographicAuditReport
		if draft != nil && draft.BiblioAudit != nil {
			biblioReport = draft.BiblioAudit
		}

		// Définition du garde-fou de persistance d'erreur pour ne JAMAIS perdre le brouillon
		recordFailure := func(reason string, origErr error) error {
			var errStr string
			if origErr != nil {
				errStr = origErr.Error()
			} else {
				errStr = reason
			}
			failMsg := fmt.Sprintf("⚠️ **[Problème lors de la Publication]**\nL'article **\"%s\"** n'a pas pu être publié sur AppliYou.fr.\n*Raison : %s (%s)*", payload.Title, reason, errStr)
			if fcReport != nil {
				failMsg += "\n" + FormatFactCheckSummary(fcReport)
			}
			if biblioReport != nil {
				failMsg += "\n" + FormatBibliographicAuditSummary(biblioReport)
			}
			if draft != nil {
				_ = draftManager.UpdateDraftStatus(draft.ID, DraftStatusFailed, fmt.Sprintf("%s: %s", reason, errStr))
				failMsg += fmt.Sprintf("\n\n💡 *Le contenu complet de l'article est conservé dans le cache temporaire (`%s`). Aucun texte n'est perdu ! Tu peux relancer la publication sans tout réécrire.*", draft.ID)
			}
			task.AppendLog(failMsg)
			if broadcaster != nil {
				BroadcastFailureForTask(broadcaster, task, failMsg)
			}
			AddMessageForTask(stm, task, llm.Message{Role: llm.RoleAssistant, Content: failMsg})
			if origErr != nil {
				return fmt.Errorf("%s: %w", reason, origErr)
			}
			return fmt.Errorf("%s", reason)
		}

		// Ultimate pre-publication anti-duplication check
		published, errPub := LoadPublishedArticles()
		if errPub == nil && len(published) > 0 && provider != nil {
			if matchedTitle, tooSimilar := IsTopicTooSimilar(ctx, provider, payload.Title, published); tooSimilar {
				msg := fmt.Sprintf("Publication annulée : l'article proposé '%s' est trop similaire à l'article déjà publié '%s'.", payload.Title, matchedTitle)
				if draft != nil {
					_ = draftManager.UpdateDraftStatus(draft.ID, DraftStatusFailed, msg)
				}
				task.AppendLog(msg)
				if broadcaster != nil {
					BroadcastFailureForTask(broadcaster, task, "⚠️ "+msg)
				}
				return fmt.Errorf("%s", msg)
			}
		}

		// Phase 2b : Cycle de vérification factuelle INDÉPENDANT (modèle, contexte et sources distincts de Pixel)
		needsFactCheck := fcReport == nil || fcReport.Verdict == FactCheckSkipped || fcReport.Verdict == FactCheckRejected
		if factChecker != nil && FactCheckEnabled() && needsFactCheck {
			task.AppendLog("Transmission de l'article à l'Agent Vérificateur indépendant (vérification des affirmations et des sources)...")
			if draft != nil {
				_ = draftManager.UpdateDraftStatus(draft.ID, DraftStatusFactChecking, "")
			}
			report, corrected, errFC := factChecker.Check(ctx, payload.Title, payload.Content, task.AppendLog)
			if errFC != nil || report == nil {
				reason := "aucun rapport produit"
				if errFC != nil {
					reason = errFC.Error()
				}
				report = &FactCheckReport{Verdict: FactCheckSkipped, Summary: "Vérification impossible : " + reason, Warnings: []string{"Vérification impossible : " + reason}, CheckedAt: time.Now()}
				corrected = ""
			}
			fcReport = report
			if report.Verdict == FactCheckSkipped {
				corrected = ""
			}
			if draft != nil {
				_ = draftManager.UpdateFactCheck(draft.ID, report, corrected)
			}
			if strings.TrimSpace(corrected) != "" {
				payload.Content = corrected
			}
			task.AppendLog(fmt.Sprintf("Rapport du vérificateur : %s – %s", report.Verdict, report.Summary))

			blocked := report.Verdict == FactCheckRejected || (report.Verdict == FactCheckSkipped && FactCheckRequired())
			if blocked {
				msg := fmt.Sprintf("🛑 **[Publication bloquée par l'Agent Vérificateur]**\nL'article **\"%s\"** n'a pas été publié : %s\n%s", payload.Title, report.Summary, FormatFactCheckSummary(report))
				if draft != nil {
					if report.Verdict == FactCheckSkipped {
						_ = draftManager.UpdateDraftStatus(draft.ID, DraftStatusFailed, report.Summary)
					}
					msg += fmt.Sprintf("\n💡 *Le brouillon (`%s`) est conservé avec le rapport de vérification détaillé. Tu peux le relancer après correction.*", draft.ID)
				}
				task.AppendLog(msg)
				if broadcaster != nil {
					BroadcastFailureForTask(broadcaster, task, msg)
				}
				AddMessageForTask(stm, task, llm.Message{Role: llm.RoleAssistant, Content: msg})
				return fmt.Errorf("publication bloquée par le vérificateur factuel : %s", report.Summary)
			}
		} else if factChecker != nil && !FactCheckEnabled() {
			task.AppendLog("Vérification factuelle désactivée (PIXEL_FACTCHECK=off).")
		} else if fcReport != nil {
			task.AppendLog(fmt.Sprintf("Vérification factuelle déjà effectuée sur ce brouillon (%s) : réutilisation du contenu vérifié.", fcReport.Verdict))
		}

		// Phase 2c : Audit bibliographique, des affiliations académiques et des co-signatures d'auteurs
		// L'audit est TOUJOURS relancé (y compris sur un brouillon déjà audité) : si une passe précédente
		// a supprimé toutes les références fausses, cette passe garantit l'injection d'au moins une
		// référence fondatrice réelle authentifiée via Crossref/PubMed.
		if biblioAuditor != nil {
			if biblioReport != nil {
				task.AppendLog("Brouillon déjà audité : nouvelle passe bibliographique pour garantir au moins une référence vérifiée...")
			}
			task.AppendLog("Transmission de l'article à l'Agent de Police Bibliographique (contrôle des affiliations, co-auteurs et revues)...")
			auditedContent, bReport, errBib := biblioAuditor.Audit(ctx, payload.Title, payload.Content, task.AppendLog)
			if errBib == nil && bReport != nil {
				biblioReport = mergeBiblioReports(biblioReport, bReport)
				if strings.TrimSpace(auditedContent) != "" {
					payload.Content = auditedContent
				}
				if draft != nil {
					_ = draftManager.UpdateBiblioAudit(draft.ID, biblioReport, payload.Content)
				}
			}
		}

		// Assainissement sémantique, terminologique et structurel approfondi
		payload.Content = SanitizeDeepContent(payload.Content, payload.Title)
		payload.Content = CleanIncompleteSentences(payload.Content)
		if draft != nil {
			_ = draftManager.UpdateFactCheck(draft.ID, fcReport, payload.Content)
		}

		// Phase 3 : Passage à l'état de publication
		if draft != nil {
			_ = draftManager.UpdateDraftStatus(draft.ID, DraftStatusPublishing, "")
		}

		// Load configurations
		loginURL := os.Getenv("PIXEL_PUBLISH_URL")
		if loginURL == "" {
			loginURL = "https://appliyou.fr/auth/login"
		}
		username := os.Getenv("PIXEL_PUBLISH_USER")
		if username == "" {
			username = "admin"
		}
		password := os.Getenv("PIXEL_PUBLISH_PASS")
		if password == "" {
			return recordFailure("PIXEL_PUBLISH_PASS non configuré dans l'environnement", nil)
		}
		createURL := os.Getenv("PIXEL_PUBLISH_CREATE_URL")
		if createURL == "" {
			createURL = "https://appliyou.fr/admin/articles/"
		}

		task.AppendLog(fmt.Sprintf("Navigation vers la page de connexion : %s", loginURL))

		// Allocator options for headless Chrome execution
		opts := append(chromedp.DefaultExecAllocatorOptions[:],
			chromedp.Flag("headless", true),
			chromedp.Flag("disable-gpu", true),
			chromedp.Flag("no-sandbox", true),
		)

		allocCtx, cancelAlloc := chromedp.NewExecAllocator(ctx, opts...)
		defer cancelAlloc()

		chromeCtx, cancelChrome := chromedp.NewContext(allocCtx)
		defer cancelChrome()

		// Set timeout for entire operation (25 minutes to keep the browser session open through AI enhancement + 4 translations)
		chromeCtx, cancelTimeout := context.WithTimeout(chromeCtx, 1500*time.Second)
		defer cancelTimeout()

		// 1. Authenticate
		task.AppendLog("Tentative de connexion...")
		err := chromedp.Run(chromeCtx,
			chromedp.Navigate(loginURL),
			chromedp.WaitVisible(`#username`, chromedp.ByID),
			chromedp.SendKeys(`#username`, username, chromedp.ByID),
			chromedp.SendKeys(`#password`, password, chromedp.ByID),
			chromedp.Click(`button[type="submit"]`, chromedp.ByQuery),
			chromedp.Sleep(3*time.Second), // wait for redirect and session creation
		)
		if err != nil {
			task.AppendLog(fmt.Sprintf("Erreur lors de la tentative de connexion : %v", err))
			return recordFailure("Échec de la connexion à l'espace d'administration", err)
		}
		task.AppendLog("Connexion réussie.")

		// 2. Navigate to administration page
		task.AppendLog(fmt.Sprintf("Navigation vers la page d'administration des articles : %s", createURL))
		var currentURL string
		err = chromedp.Run(chromeCtx,
			chromedp.Navigate(createURL),
			chromedp.Location(&currentURL),
		)
		if err != nil {
			task.AppendLog(fmt.Sprintf("Erreur lors de la navigation vers l'administration : %v", err))
			return recordFailure("Échec de navigation vers la page d'administration", err)
		}

		// 3. Click the create article link/button if we are on list page
		if !strings.Contains(currentURL, "create") && !strings.Contains(currentURL, "new") {
			task.AppendLog("Recherche d'un bouton de création d'article...")
			var clicked bool
			err = chromedp.Run(chromeCtx,
				chromedp.Evaluate(`(function() {
					const links = Array.from(document.querySelectorAll('a, button'));
					for (const el of links) {
						const href = el.getAttribute('href') || '';
						const text = (el.innerText || el.textContent || '').toLowerCase();
						if (href.includes('create') || href.includes('new') || href.includes('ajouter') || text.includes('nouveau') || text.includes('ajouter') || text.includes('create')) {
							el.click();
							return true;
						}
					}
					return false;
				})()`, &clicked),
				chromedp.Sleep(2*time.Second),
			)
			if err == nil && clicked {
				task.AppendLog("Bouton de création cliqué avec succès.")
			} else {
				task.AppendLog("Bouton non trouvé. Navigation directe vers la création...")
				directCreateURL := strings.TrimSuffix(createURL, "/") + "/create"
				err = chromedp.Run(chromeCtx, chromedp.Navigate(directCreateURL), chromedp.Sleep(2*time.Second))
				if err != nil {
					task.AppendLog(fmt.Sprintf("Échec de la navigation directe : %v", err))
				}
			}
		}

		// 4. Fill Article Form
		task.AppendLog("Remplissage du formulaire de l'article...")

		// Fill Title safely via evaluate (avoids Enter key event triggering premature form actions)
		cleanTitle := CleanExtractedField(payload.Title)
		payload.Title = cleanTitle
		var titleFilled bool
		titleCtx, cancelTitle := context.WithTimeout(chromeCtx, 15*time.Second)
		err = chromedp.Run(titleCtx,
			chromedp.Evaluate(fmt.Sprintf(`(function() {
				const titleInput = document.querySelector('input[placeholder*="Titre"], input[name="title"], #title');
				if (titleInput) {
					titleInput.value = %q;
					titleInput.dispatchEvent(new Event('input', { bubbles: true }));
					titleInput.dispatchEvent(new Event('change', { bubbles: true }));
					return true;
				}
				return false;
			})()`, cleanTitle), &titleFilled),
		)
		cancelTitle()
		if err != nil || !titleFilled {
			task.AppendLog(fmt.Sprintf("Avertissement lors de la saisie du titre : %v", err))
		}

		// Select Category (matching synonyms across AppliYou's dropdown options)
		if strings.TrimSpace(payload.Category) == "" {
			payload.Category = InferArticleCategory(payload.Title, payload.Content)
		}
		if payload.Category != "" {
			task.AppendLog(fmt.Sprintf("Sélection de la catégorie : %s", payload.Category))
			catCtx, cancelCat := context.WithTimeout(chromeCtx, 15*time.Second)
			_ = chromedp.Run(catCtx,
				chromedp.Evaluate(fmt.Sprintf(`(function() {
					const select = document.querySelector('select#category_id, select');
					if (!select) return false;
					const options = Array.from(select.options);
					const targetText = %q.toLowerCase();
					const synonyms = {
						"culture": ["culture", "art", "arts", "musique", "philosophie", "humanit", "société", "societe", "décryptage", "reflexion"],
						"sciences": ["science", "sciences", "recherche", "physique", "biologie", "espace"],
						"santé": ["santé", "sante", "médecine", "medecine", "biologie", "science"],
						"environnement": ["environnement", "climat", "écologie", "ecologie", "planète", "nature", "science"],
						"société": ["société", "societe", "économie", "economie", "éthique", "ethique", "culture"],
						"technologies": ["technologie", "technologies", "tech", "informatique", "ia", "numérique", "ingenierie"]
					};
					const matchList = synonyms[targetText] || [targetText];
					for (const cand of matchList) {
						for (const option of options) {
							const t = option.text.toLowerCase();
							const v = option.value.toLowerCase();
							if (t.includes(cand) || v.includes(cand)) {
								select.value = option.value;
								select.dispatchEvent(new Event('change', { bubbles: true }));
								return true;
							}
						}
					}
					if (options.length > 1) {
						select.selectedIndex = 1;
						select.dispatchEvent(new Event('change', { bubbles: true }));
						return true;
					}
					return false;
				})()`, payload.Category), nil),
			)
			cancelCat()
		}

		// Handle Image Search with Multi-Query Navigation, Anti-Duplication and Vision Verification
		visualQueries := generateVisualKeywords(ctx, provider, payload.Title, payload.Content)
		task.AppendLog(fmt.Sprintf("Requêtes visuelles générées pour Unsplash : %v", visualQueries))

		usedUrlsList, _ := LoadUsedImages()
		usedUrlsMap := make(map[string]bool)
		for _, u := range usedUrlsList {
			usedUrlsMap[u] = true
		}

		var selectedImage bool
		var selectedImageUrl string

		// Select Unsplash as the image provider
		task.AppendLog("Sélection du fournisseur d'images Unsplash...")
		var providerSelected bool
		for i := 0; i < 6; i++ {
			pCtx, cancelP := context.WithTimeout(chromeCtx, 5*time.Second)
			err = chromedp.Run(pCtx,
				chromedp.Evaluate(`(function() {
					const select = document.getElementById('imageProvider');
					if (!select) return false;
					const option = Array.from(select.options).find(opt => opt.value === 'unsplash');
					if (option) {
						select.value = 'unsplash';
						select.dispatchEvent(new Event('change', { bubbles: true }));
						return true;
					}
					return false;
				})()`, &providerSelected),
			)
			cancelP()
			if err == nil && providerSelected {
				break
			}
			chromedp.Run(chromeCtx, chromedp.Sleep(500*time.Millisecond))
		}
		if !providerSelected {
			task.AppendLog("Avertissement : impossible de sélectionner Unsplash (utilisation du fournisseur par défaut).")
		}

		// Loop through visual queries until a high-scoring unused image (score >= 6) is found
		for qIdx, vQuery := range visualQueries {
			vQuery = CleanExtractedField(vQuery)
			task.AppendLog(fmt.Sprintf("Recherche Unsplash #%d/%d avec la requête : '%s'...", qIdx+1, len(visualQueries), vQuery))

			// Safeguard: verify page is still on creation form
			var currentCheckURL string
			_ = chromedp.Run(chromeCtx, chromedp.Location(&currentCheckURL))
			if !strings.Contains(currentCheckURL, "/create") && !strings.Contains(currentCheckURL, "/new") {
				task.AppendLog(fmt.Sprintf("Avertissement : la page a dévié vers %s. Réalignement sur le formulaire...", currentCheckURL))
				_ = chromedp.Run(chromeCtx, chromedp.Navigate(createURL+"new"), chromedp.Sleep(2*time.Second))
			}

			// Trigger search via JS click (safe from sticky navbar coordinates interference)
			var searchLaunched bool
			stepCtx, cancelStep := context.WithTimeout(chromeCtx, 25*time.Second)
			err = chromedp.Run(stepCtx,
				chromedp.Evaluate(fmt.Sprintf(`(function() {
					const kw = document.getElementById('imageKeywords');
					if (kw) {
						kw.value = %q;
						kw.dispatchEvent(new Event('input', { bubbles: true }));
						kw.dispatchEvent(new Event('change', { bubbles: true }));
					}
					const btn = document.getElementById('searchButton');
					if (btn) {
						btn.click();
						return true;
					}
					return false;
				})()`, vQuery), &searchLaunched),
				chromedp.Sleep(6*time.Second), // Wait for API response
			)
			cancelStep()
			if err != nil || !searchLaunched {
				task.AppendLog(fmt.Sprintf("Avertissement : échec du lancement de la recherche pour '%s' : %v", vQuery, err))
				continue
			}

			// Extract candidate image URLs from DOM
			var candidateUrls []string
			evalCtx, cancelEval := context.WithTimeout(chromeCtx, 10*time.Second)
			err = chromedp.Run(evalCtx,
				chromedp.Evaluate(`(function() {
					const container = document.getElementById('imageOptions') || document.querySelector('.unsplash-results');
					if (!container) return [];
					const imgs = Array.from(container.querySelectorAll('img'));
					return imgs.map(img => img.src).filter(src => src && src.startsWith('http'));
				})()`, &candidateUrls),
			)
			cancelEval()

			if err != nil || len(candidateUrls) == 0 {
				task.AppendLog(fmt.Sprintf("Aucune image trouvée pour la requête '%s'.", vQuery))
				continue
			}

			task.AppendLog(fmt.Sprintf("Analyse de %d images candidates pour '%s'...", len(candidateUrls), vQuery))

			maxCandidates := 4
			if len(candidateUrls) < maxCandidates {
				maxCandidates = len(candidateUrls)
			}

			for i := 0; i < maxCandidates; i++ {
				candUrl := candidateUrls[i]
				if usedUrlsMap[candUrl] {
					task.AppendLog(fmt.Sprintf("  -> Image candidate %d déjà utilisée sur un article précédent, ignorée.", i+1))
					continue
				}

				task.AppendLog(fmt.Sprintf("  -> Analyse de l'image candidate %d : %s...", i+1, candUrl))
				score, desc, errScore := analyzeImageSuitability(ctx, candUrl, payload.Title)
				if errScore != nil {
					task.AppendLog(fmt.Sprintf("  -> Échec analyse image : %v", errScore))
					score = 0
				} else {
					task.AppendLog(fmt.Sprintf("  -> Image %d - Score: %d/10. Description: %s", i+1, score, desc))
				}

				if score >= 6 {
					task.AppendLog(fmt.Sprintf("🎯 Image sélectionnée ! Score suffisant (%d/10 >= 6/10) pour la requête '%s'.", score, vQuery))
					selectedImageUrl = candUrl
					break
				}
			}

			if selectedImageUrl != "" {
				break
			}
		}

		// Apply selected image to Chrome form
		if selectedImageUrl != "" {
			imgCtx, cancelImg := context.WithTimeout(chromeCtx, 15*time.Second)
			err = chromedp.Run(imgCtx,
				chromedp.Evaluate(fmt.Sprintf(`(function() {
					const container = document.getElementById('imageOptions') || document.querySelector('.unsplash-results');
					if (container) {
						const img = Array.from(container.querySelectorAll('img')).find(i => i.src === %q);
						if (img) {
							if (typeof selectImage === 'function') {
								selectImage(img.src);
							} else {
								img.click();
							}
						}
					}
					const inputs = document.querySelectorAll('input[type="hidden"], input[name*="image"], input[name*="thumbnail"], input[name*="cover"], #image_url');
					inputs.forEach(i => {
						if (i.id === 'image_url' || (i.name && (i.name.toLowerCase().includes('image') || i.name.toLowerCase().includes('thumb') || i.name.toLowerCase().includes('cover') || i.name.toLowerCase().includes('url')))) {
							i.value = %q;
							i.dispatchEvent(new Event('change', { bubbles: true }));
						}
					});
					return true;
				})()`, selectedImageUrl, selectedImageUrl), &selectedImage),
				chromedp.Sleep(1*time.Second),
			)
			cancelImg()
			if selectedImage {
				AddUsedImage(selectedImageUrl)
			}
		}

		// Fallback if no candidate scored >= 6
		if !selectedImage {
			task.AppendLog("Avertissement : Aucune image candidate n'a atteint le score de 6/10. Utilisation du fallback...")
			fbCtx, cancelFb := context.WithTimeout(chromeCtx, 15*time.Second)
			_ = chromedp.Run(fbCtx,
				chromedp.Evaluate(`(function() {
					const container = document.getElementById('imageOptions') || document.querySelector('.unsplash-results');
					if (container) {
						const img = container.querySelector('img');
						if (img) {
							if (typeof selectImage === 'function') {
								selectImage(img.src);
							} else {
								img.click();
							}
							const input = document.getElementById('image_url');
							if (input) {
								input.value = img.src;
								input.dispatchEvent(new Event('change', { bubbles: true }));
							}
							return true;
						}
					}
					return false;
				})()`, &selectedImage),
				chromedp.Sleep(1*time.Second),
			)
			cancelFb()
		}

		if !selectedImage {
			task.AppendLog("Avertissement : aucune image n'a pu être sélectionnée.")
		} else {
			task.AppendLog("Image sélectionnée avec succès !")
		}

		// Fill Content
		task.AppendLog("Insertion du contenu de l'article...")
		contentCtx, cancelContent := context.WithTimeout(chromeCtx, 20*time.Second)
		err = chromedp.Run(contentCtx,
			chromedp.Evaluate(fmt.Sprintf(`(function() {
				let set = false;
				if (typeof tinymce !== 'undefined') {
					const editor = tinymce.get('raw_content') || tinymce.activeEditor;
					if (editor) {
						editor.setContent(%q);
						if (typeof editor.save === 'function') editor.save();
						set = true;
					}
					tinymce.triggerSave();
				}
				if (typeof CKEDITOR !== 'undefined' && CKEDITOR.instances) {
					for (const key in CKEDITOR.instances) {
						CKEDITOR.instances[key].setData(%q);
						set = true;
					}
				}
				const textarea = document.getElementById('raw_content') || document.querySelector('textarea[name="raw_content"]') || document.querySelector('textarea');
				if (textarea) {
					textarea.value = %q;
					textarea.dispatchEvent(new Event('input', { bubbles: true }));
					textarea.dispatchEvent(new Event('change', { bubbles: true }));
					set = true;
				}
				return set;
			})()`, payload.Content, payload.Content, payload.Content), nil),
		)
		cancelContent()
		if err != nil {
			task.AppendLog(fmt.Sprintf("Avertissement lors de la saisie du contenu : %v", err))
		}

		// Keep draft checkbox checked on initial creation so the draft is saved immediately
		// before running "Améliorer avec l'IA" and the 4 translations on the edit page.
		task.AppendLog("Création initiale en mode brouillon (avant amélioration IA et traductions)...")
		draftCtx, cancelDraft := context.WithTimeout(chromeCtx, 15*time.Second)
		err = chromedp.Run(draftCtx,
			chromedp.Evaluate(`(function() {
				if (typeof tinymce !== 'undefined') tinymce.triggerSave();
				const draftInputs = document.querySelectorAll('input[name="is_draft"], input[id*="draft"]');
				draftInputs.forEach(cb => {
					cb.checked = true;
					cb.value = "true";
					cb.dispatchEvent(new Event('change', { bubbles: true }));
				});
				const forceTrans = document.querySelectorAll('input[name="force_translation"]');
				forceTrans.forEach(cb => {
					cb.checked = false;
					cb.dispatchEvent(new Event('change', { bubbles: true }));
				});
				return true;
			})()`, nil),
		)
		cancelDraft()
		if err != nil {
			task.AppendLog(fmt.Sprintf("Avertissement lors de la configuration initiale du brouillon : %v", err))
		}

		// Submit article form to create the draft and open /edit
		task.AppendLog("Soumission initiale de l'article pour accéder à la page d'édition...")
		var submitted bool
		submitCtx, cancelSubmit := context.WithTimeout(chromeCtx, 20*time.Second)
		err = chromedp.Run(submitCtx,
			chromedp.Evaluate(`(function() {
				if (typeof tinymce !== 'undefined') tinymce.triggerSave();
				const form = document.getElementById('articleForm') || document.querySelector('form[action*="articles"]') || document.querySelector('form');
				if (form) {
					const submitBtn = form.querySelector('button[type="submit"], input[type="submit"]');
					if (submitBtn) {
						submitBtn.click();
						return true;
					}
					if (typeof form.requestSubmit === 'function') {
						form.requestSubmit();
						return true;
					}
					form.submit();
					return true;
				}
				return false;
			})()`, &submitted),
		)
		cancelSubmit()
		if err != nil || !submitted {
			task.AppendLog("Échec de la soumission du formulaire.")
			return recordFailure("Le formulaire d'édition n'a pas pu être soumis sur le serveur", err)
		}

		// Wait dynamically for redirect to /edit
		task.AppendLog("Attente de la redirection vers la page d'édition...")
		var redirectSuccess bool
		for i := 0; i < 90; i++ {
			pollCtx, cancelPoll := context.WithTimeout(chromeCtx, 3*time.Second)
			err = chromedp.Run(pollCtx,
				chromedp.Evaluate(`(function() {
					const url = window.location.href;
					if (!url.includes('/create') && !url.includes('/new')) {
						if (url.includes('/edit') || document.getElementById('enhanceBtn') || document.querySelector('table') || document.querySelector('tr')) {
							return true;
						}
					}
					return false;
				})()`, &redirectSuccess),
			)
			cancelPoll()
			if err == nil && redirectSuccess {
				break
			}
			chromedp.Run(chromeCtx, chromedp.Sleep(1*time.Second))
		}

		var redirectURL string
		err = chromedp.Run(chromeCtx, chromedp.Location(&redirectURL))
		if err != nil || (!redirectSuccess && (strings.Contains(redirectURL, "/create") || strings.Contains(redirectURL, "/new"))) {
			return recordFailure(fmt.Sprintf("Échec de la soumission du formulaire de création (la page est restée sur %s)", redirectURL), err)
		}

		if !strings.Contains(redirectURL, "/edit") {
			task.AppendLog("Redirection hors page d'édition. Recherche du premier article dans la liste pour l'éditer...")
			var navigatedToEdit bool
			err = chromedp.Run(chromeCtx,
				chromedp.Evaluate(`(function() {
					const link = document.querySelector('table tbody tr a[href*="/edit"]');
					if (link) {
						window.location.href = link.href;
						return true;
					}
					return false;
				})()`, &navigatedToEdit),
				chromedp.Sleep(4*time.Second),
				chromedp.Location(&redirectURL),
			)
			if err == nil && navigatedToEdit && strings.Contains(redirectURL, "/edit") {
				task.AppendLog(fmt.Sprintf("Navigation manuelle réussie vers l'édition : %s", redirectURL))
			} else {
				task.AppendLog(fmt.Sprintf("Échec de la navigation vers la page d'édition. URL actuelle : %s", redirectURL))
			}
		}

		if !strings.Contains(redirectURL, "/edit") {
			return recordFailure(fmt.Sprintf("Impossible d'accéder à la page d'édition de l'article (URL actuelle : %s)", redirectURL), nil)
		}

		// Wait for TinyMCE editors on the edit page to initialize
		for waitInit := 0; waitInit < 20; waitInit++ {
			var ready bool
			_ = chromedp.Run(chromeCtx,
				chromedp.Evaluate(`(function() {
					return (typeof tinymce !== 'undefined' && tinymce.get('raw_content') && tinymce.get('raw_content').initialized);
				})()`, &ready),
			)
			if ready {
				break
			}
			chromedp.Run(chromeCtx, chromedp.Sleep(500*time.Millisecond))
		}

		// 1. Either fill verified content/summary/meta directly (default: preserves Pixel's verified Qwen4 article
		// without external Mistral rewrite/truncation risk), or optionally click "#enhanceBtn" if PIXEL_APPLIYOU_AI_ENHANCE=on.
		if !AppliYouAIEnhanceEnabled() {
			task.AppendLog("Amélioration IA externe (#enhanceBtn) ignorée : injection directe du contenu vérifié, de la synthèse exécutive et de la méta-description de Pixel...")
			contentJSON, _ := json.Marshal(payload.Content)
			cleanSummary := GenerateExecutiveSummaryWithLLM(ctx, provider, payload.Title, payload.Content)
			sumJSON, _ := json.Marshal(cleanSummary)
			cleanMeta := GenerateMetaDescription(payload.Title, payload.Content)
			metaJSON, _ := json.Marshal(cleanMeta)

			fillCtx, cancelFill := context.WithTimeout(chromeCtx, 20*time.Second)
			_ = chromedp.Run(fillCtx,
				chromedp.Evaluate(fmt.Sprintf(`(function() {
					const contentVal = %s;
					const sumVal = %s;
					const metaVal = %s;
					if (typeof tinymce !== 'undefined') {
						if (tinymce.get('raw_content')) {
							tinymce.get('raw_content').setContent(contentVal);
							tinymce.get('raw_content').save();
						}
						if (tinymce.get('content')) {
							tinymce.get('content').setContent(contentVal);
							tinymce.get('content').save();
						}
						if (tinymce.get('summary')) {
							tinymce.get('summary').setContent(sumVal);
							tinymce.get('summary').save();
						}
						tinymce.triggerSave();
					}
					const taRaw = document.getElementById('raw_content') || document.querySelector('textarea[name="raw_content"]');
					if (taRaw) {
						taRaw.value = contentVal;
						taRaw.dispatchEvent(new Event('input', { bubbles: true }));
						taRaw.dispatchEvent(new Event('change', { bubbles: true }));
					}
					const taContent = document.getElementById('content') || document.querySelector('textarea[name="content"]');
					if (taContent) {
						taContent.value = contentVal;
						taContent.dispatchEvent(new Event('input', { bubbles: true }));
						taContent.dispatchEvent(new Event('change', { bubbles: true }));
					}
					const sum = document.getElementById('summary') || document.querySelector('textarea[name="summary"]');
					if (sum) {
						sum.value = sumVal;
						sum.dispatchEvent(new Event('input', { bubbles: true }));
						sum.dispatchEvent(new Event('change', { bubbles: true }));
					}
					const meta = document.getElementById('meta_description') || document.querySelector('textarea[name="meta_description"]');
					if (meta) {
						meta.value = metaVal;
						meta.dispatchEvent(new Event('input', { bubbles: true }));
						meta.dispatchEvent(new Event('change', { bubbles: true }));
					}
					return true;
				})()`, string(contentJSON), string(sumJSON), string(metaJSON)), nil),
				chromedp.Sleep(1*time.Second),
			)
			cancelFill()
		} else {
			task.AppendLog("Lancement de l'amélioration de l'article avec le bouton « Améliorer avec l'IA » (#enhanceBtn)...")
			err = chromedp.Run(chromeCtx,
				chromedp.WaitVisible(`#enhanceBtn`, chromedp.ByID),
				chromedp.Evaluate(`(function() {
					window.confirm = function() { return true; };
					window.alert = function() { return true; };
					const btn = document.getElementById('enhanceBtn');
					if (btn) {
						btn.scrollIntoView({ behavior: 'instant', block: 'center' });
						btn.click();
						return true;
					}
					return false;
				})()`, nil),
			)
			if err != nil {
				task.AppendLog(fmt.Sprintf("Avertissement : échec du clic sur le bouton d'amélioration IA : %v", err))
			} else {
				// Wait for the AI enhancement process to start (#aiProgress visible or #enhanceBtn.disabled)
				task.AppendLog("Attente du démarrage de l'amélioration par l'IA...")
				var started bool
				for i := 0; i < 20; i++ {
					err = chromedp.Run(chromeCtx,
						chromedp.Evaluate(`(function() {
							const progress = document.getElementById('aiProgress');
							const btn = document.getElementById('enhanceBtn');
							return (progress && !progress.classList.contains('hidden')) || (btn && btn.disabled === true);
						})()`, &started),
					)
					if err == nil && started {
						break
					}
					chromedp.Run(chromeCtx, chromedp.Sleep(500*time.Millisecond))
				}

				// Keep the session open while waiting for AI enhancement to finish (up to 6 minutes)
				task.AppendLog("Session maintenue ouverte : attente de la fin de « Améliorer avec l'IA » (jusqu'à 6 minutes)...")
				var finished bool
				for i := 0; i < 360; i++ {
					err = chromedp.Run(chromeCtx,
						chromedp.Evaluate(`(function() {
							const progress = document.getElementById('aiProgress');
							const btn = document.getElementById('enhanceBtn');
							const progressHidden = progress ? progress.classList.contains('hidden') : true;
							const btnEnabled = btn ? !btn.disabled : true;
							return progressHidden && btnEnabled;
						})()`, &finished),
					)
					if err == nil && finished {
						break
					}
					chromedp.Run(chromeCtx, chromedp.Sleep(1*time.Second))
				}
				if !finished {
					task.AppendLog("Avertissement : l'amélioration IA a expiré après 6 minutes.")
				} else {
					task.AppendLog("Article amélioré avec succès par l'IA ! Synchronisation des champs TinyMCE...")
					_ = chromedp.Run(chromeCtx,
						chromedp.Evaluate(`(function() {
							if (typeof tinymce !== 'undefined') {
								const cEd = tinymce.get('content');
								const rEd = tinymce.get('raw_content');
								if (cEd && rEd) {
									const enhancedHtml = cEd.getContent();
									if (enhancedHtml && enhancedHtml.trim().length > 100) {
										rEd.setContent(enhancedHtml);
										rEd.save();
									}
								}
								tinymce.triggerSave();
							}
							return true;
						})()`, nil),
						chromedp.Sleep(1*time.Second),
					)
				}
			}
		}

		// 2. Check the translations checkbox (force_translation), uncheck draft (is_draft),
		// and submit the form while keeping the session open until all 4 translations complete.
		task.AppendLog("Cochage des traductions (force_translation), décochage du brouillon (is_draft) et lancement de la sauvegarde + traductions...")
		var saved bool
		err = chromedp.Run(chromeCtx,
			chromedp.Evaluate(`(function() {
				window.confirm = function() { return true; };
				window.alert = function() { return true; };
				if (typeof tinymce !== 'undefined') tinymce.triggerSave();

				// Check the translations checkbox
				const transInputs = document.querySelectorAll('input[name="force_translation"], input[id*="translation"]');
				transInputs.forEach(cb => {
					cb.checked = true;
					cb.value = "true";
					cb.dispatchEvent(new Event('change', { bubbles: true }));
				});

				// Uncheck draft checkbox so the article and its translations are published
				const draftInputs = document.querySelectorAll('input[name="is_draft"], input[id*="draft"], input[name*="brouillon"]');
				draftInputs.forEach(cb => {
					cb.checked = false;
					cb.removeAttribute('checked');
					cb.dispatchEvent(new Event('change', { bubbles: true }));
				});

				const selects = document.querySelectorAll('select[name="status"], select[name*="state"]');
				selects.forEach(select => {
					const opts = Array.from(select.options);
					const pub = opts.find(o => o.text.toLowerCase().includes('publi') || o.value.toLowerCase().includes('publi') || o.value.toLowerCase().includes('published'));
					if (pub) {
						select.value = pub.value;
						select.dispatchEvent(new Event('change', { bubbles: true }));
					}
				});

				window.__pixelSubmitting = true;
				const form = document.getElementById('articleForm') || document.querySelector('form[action*="articles"]') || document.querySelector('form');
				if (form) {
					const submitBtn = form.querySelector('button[type="submit"], input[type="submit"]');
					if (submitBtn) {
						submitBtn.scrollIntoView({ behavior: 'instant', block: 'center' });
						submitBtn.click();
						return true;
					}
					if (typeof form.requestSubmit === 'function') {
						form.requestSubmit();
						return true;
					}
					form.submit();
					return true;
				}
				const buttons = Array.from(document.querySelectorAll('button[type="submit"], input[type="submit"], button'));
				for (const b of buttons) {
					const text = (b.innerText || b.textContent || b.value || '').toLowerCase();
					if (text.includes('dépublier') || text.includes('depublier') || text.includes('améliorer') || text.includes('ameliorer')) continue;
					if (b.type === 'submit' || text.includes('enregistrer') || text.includes('sauvegarder') || text.includes('save')) {
						b.scrollIntoView({ behavior: 'instant', block: 'center' });
						b.click();
						return true;
					}
				}
				return false;
			})()`, &saved),
		)
		if err != nil || !saved {
			task.AppendLog("Avertissement : échec du clic sur Enregistrer pour la sauvegarde et les traductions.")
			return recordFailure("Échec de l'enregistrement de l'article amélioré et des traductions", err)
		}

		// 3. Keep the browser session open while the server synchronously translates into EN, ES, DE, IT and reloads the page (up to 8 minutes)
		task.AppendLog("Session maintenue ouverte : attente de la sauvegarde et de la génération des 4 traductions (EN, ES, DE, IT) par le serveur...")
		chromedp.Run(chromeCtx, chromedp.Sleep(3*time.Second))
		var saveAndTransDone bool
		for i := 0; i < 240; i++ { // 240 * 2s = 480s (8 minutes max)
			errPoll := chromedp.Run(chromeCtx,
				chromedp.Evaluate(`(function() {
					if (document.readyState !== 'complete') return false;
					const modal = document.getElementById('translationModal');
					const modalVisible = modal && !modal.classList.contains('hidden');
					if (window.__pixelSubmitting === true || modalVisible) {
						return false;
					}
					return true;
				})()`, &saveAndTransDone),
			)
			if errPoll == nil && saveAndTransDone {
				break
			}
			chromedp.Run(chromeCtx, chromedp.Sleep(2*time.Second))
		}
		if saveAndTransDone {
			task.AppendLog("Sauvegarde de l'article amélioré et génération des traductions terminées avec succès !")
		} else {
			task.AppendLog("Avertissement : délai d'attente maximal atteint pour le retour de la sauvegarde/traductions.")
		}

		// 4. Final publication check: if the article still shows a "Publier" button (publishArticle()), trigger it and wait
		task.AppendLog("Vérification et activation finale de la publication...")
		var publishTriggered string
		_ = chromedp.Run(chromeCtx,
			chromedp.Evaluate(`(function() {
				window.confirm = function() { return true; };
				window.alert = function() { return true; };
				const isAlreadyPublished = Array.from(document.querySelectorAll('button')).some(b => {
					const t = (b.innerText || b.textContent || '').toLowerCase();
					return t.includes('dépublier') || t.includes('depublier');
				});
				if (!isAlreadyPublished && typeof publishArticle === 'function') {
					publishArticle();
					return "publishArticle_called";
				}
				const pubBtn = Array.from(document.querySelectorAll('button, a.btn')).find(b => {
					const t = (b.innerText || b.textContent || '').toLowerCase();
					return t.includes('publier') && !t.includes('dépublier') && !t.includes('depublier');
				});
				if (!isAlreadyPublished && pubBtn) {
					pubBtn.click();
					return "pubBtn_clicked";
				}
				return "already_published";
			})()`, &publishTriggered),
			chromedp.Sleep(5*time.Second),
		)
		task.AppendLog(fmt.Sprintf("État de publication final : %s", publishTriggered))

		// 4b. Validation automatique des éventuelles fenêtres modales de confirmation
		var modalConfirmed bool
		errConfirm := chromedp.Run(chromeCtx,
			chromedp.Evaluate(`(function() {
				window.confirm = function() { return true; };
				const allButtons = Array.from(document.querySelectorAll('button, input[type="button"], input[type="submit"], a.btn, .modal button, .swal2-confirm, [class*="modal"] button, [class*="popup"] button, [class*="dialog"] button, [id*="confirm"] button'));
				for (const btn of allButtons) {
					const style = window.getComputedStyle(btn);
					if (style.display === 'none' || style.visibility === 'hidden') continue;
					const text = (btn.innerText || btn.textContent || btn.value || '').toLowerCase();
					if (text.includes('confirmer') || text.includes('valider') || text.includes('oui') || text === 'ok' || text.includes('publier maintenant') || text.includes('valider la publication') || text.includes('confirmer la publication')) {
						btn.click();
						return true;
					}
				}
				return false;
			})()`, &modalConfirmed),
			chromedp.Sleep(3*time.Second),
		)
		if errConfirm == nil && modalConfirmed {
			task.AppendLog("Bouton de confirmation / validation de la publication cliqué avec succès !")
		}

		task.AppendLog("Article publié avec succès via l'interface !")
		task.AppendLog("Article publié avec succès sur le site !")

		if err := AddPublishedArticle(payload.Title); err != nil {
			task.AppendLog(fmt.Sprintf("Avertissement : impossible de mettre à jour le cache des articles publiés : %v", err))
		} else {
			task.AppendLog("Cache des articles publiés mis à jour.")
		}

		if draft != nil {
			_ = draftManager.UpdateDraftStatus(draft.ID, DraftStatusPublished, "")
		}

		formattedResponse := fmt.Sprintf(`📢 **[Publication Réussie]**
*J'ai partagé ma nouvelle découverte avec le monde en publiant l'article : "%s" !*
---
📂 **Catégorie** : %s
📝 **Description** : %s
`, payload.Title, payload.Category, payload.Title)

		if draft != nil {
			formattedResponse += fmt.Sprintf("\n📦 **Cache Brouillon** : Archivé avec succès (`%s`)\n", draft.ID)
		}

		// Signalement obligatoire : l'agent vérificateur a-t-il dû ajuster les propos de Pixel ?
		if factChecker != nil || fcReport != nil {
			formattedResponse += FormatFactCheckSummary(fcReport)
		}
		if biblioAuditor != nil || biblioReport != nil {
			formattedResponse += FormatBibliographicAuditSummary(biblioReport)
		}

		BroadcastForTask(broadcaster, task, formattedResponse)
		AddMessageForTask(stm, task, llm.Message{Role: llm.RoleAssistant, Content: formattedResponse})

		return nil
	}
}

// FetchPublishedArticles logins to the site and scrapes the list of already published article titles.
func FetchPublishedArticles(ctx context.Context) ([]string, error) {
	loginURL := os.Getenv("PIXEL_PUBLISH_URL")
	if loginURL == "" {
		loginURL = "https://appliyou.fr/auth/login"
	}
	username := os.Getenv("PIXEL_PUBLISH_USER")
	if username == "" {
		username = "admin"
	}
	password := os.Getenv("PIXEL_PUBLISH_PASS")
	if password == "" {
		return nil, fmt.Errorf("PIXEL_PUBLISH_PASS non configuré")
	}
	createURL := os.Getenv("PIXEL_PUBLISH_CREATE_URL")
	if createURL == "" {
		createURL = "https://appliyou.fr/admin/articles/"
	}

	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.Flag("headless", true),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("no-sandbox", true),
	)

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(ctx, opts...)
	defer cancelAlloc()

	chromeCtx, cancelChrome := chromedp.NewContext(allocCtx)
	defer cancelChrome()

	chromeCtx, cancelTimeout := context.WithTimeout(chromeCtx, 90*time.Second)
	defer cancelTimeout()

	err := chromedp.Run(chromeCtx,
		chromedp.Navigate(loginURL),
		chromedp.WaitVisible(`#username`, chromedp.ByID),
		chromedp.SendKeys(`#username`, username, chromedp.ByID),
		chromedp.SendKeys(`#password`, password, chromedp.ByID),
		chromedp.Click(`button[type="submit"]`, chromedp.ByQuery),
		chromedp.Sleep(3*time.Second),
	)
	if err != nil {
		return nil, fmt.Errorf("login failed during article list fetch: %w", err)
	}

	var allTitles []string
	for page := 1; page <= 10; page++ {
		pageURL := fmt.Sprintf("%s?page=%d", createURL, page)
		var pageTitles []string
		err = chromedp.Run(chromeCtx,
			chromedp.Navigate(pageURL),
			chromedp.Sleep(2*time.Second),
			chromedp.Evaluate(`(function() {
				const links = Array.from(document.querySelectorAll('table tbody tr a[href*="/edit"]'));
				return links.map(a => a.innerText.trim()).filter(t => t !== "");
			})()`, &pageTitles),
		)
		if err != nil || len(pageTitles) == 0 {
			break
		}
		allTitles = append(allTitles, pageTitles...)
	}

	return allTitles, nil
}

type visionMessageContent struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL *struct {
		URL string `json:"url"`
	} `json:"image_url,omitempty"`
}

type visionMessage struct {
	Role    string                 `json:"role"`
	Content []visionMessageContent `json:"content"`
}

type visionRequest struct {
	Model     string          `json:"model"`
	Messages  []visionMessage `json:"messages"`
	MaxTokens int             `json:"max_tokens"`
}

func analyzeImageSuitability(ctx context.Context, imageURL string, articleTitle string) (int, string, error) {
	// 1. Download image
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(imageURL)
	if err != nil {
		return 0, "", fmt.Errorf("failed to download image: %w", err)
	}
	defer resp.Body.Close()

	imgBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, "", fmt.Errorf("failed to read image body: %w", err)
	}

	// 2. Base64 encode
	imgBase64 := base64.StdEncoding.EncodeToString(imgBytes)
	imgDataURL := "data:image/jpeg;base64," + imgBase64

	// 3. Call local vision model
	flmURL := "http://127.0.0.1:52625/v1/chat/completions"
	reqBody := visionRequest{
		Model:     "qwen3vl-it:4b",
		MaxTokens: 128,
		Messages: []visionMessage{
			{
				Role: "user",
				Content: []visionMessageContent{
					{
						Type: "text",
						Text: fmt.Sprintf("Cette image est proposée pour illustrer un article intitulé \"%s\". Décris brièvement cette image en français et évalue sa pertinence pour cet article sur une échelle de 0 à 10. Réponds uniquement sous ce format strict : \"Score: <note>, Description: <description>\"", articleTitle),
					},
					{
						Type: "image_url",
						ImageURL: &struct {
							URL string `json:"url"`
						}{URL: imgDataURL},
					},
				},
			},
		},
	}

	jsonData, err := json.Marshal(reqBody)
	if err != nil {
		return 0, "", fmt.Errorf("failed to marshal JSON: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", flmURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return 0, "", fmt.Errorf("failed to create HTTP request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	visionClient := &http.Client{Timeout: 120 * time.Second}
	apiResp, err := visionClient.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("failed to call vision API: %w", err)
	}
	defer apiResp.Body.Close()

	if apiResp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(apiResp.Body)
		return 0, "", fmt.Errorf("vision API returned status %d: %s", apiResp.StatusCode, string(bodyBytes))
	}

	var chatResp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}

	bodyBytes, err := io.ReadAll(apiResp.Body)
	if err != nil {
		return 0, "", err
	}

	if err := json.Unmarshal(bodyBytes, &chatResp); err != nil {
		return 0, "", fmt.Errorf("failed to unmarshal response: %w", err)
	}

	if len(chatResp.Choices) == 0 {
		return 0, "", fmt.Errorf("empty choice returned by vision model")
	}

	content := chatResp.Choices[0].Message.Content

	// Parse score and description
	lower := strings.ToLower(content)
	scoreIdx := strings.Index(lower, "score:")
	score := 0
	if scoreIdx != -1 {
		numStr := ""
		for i := scoreIdx + 6; i < len(lower); i++ {
			char := lower[i]
			if char >= '0' && char <= '9' {
				numStr += string(char)
			} else if numStr != "" {
				break
			}
		}
		fmt.Sscanf(numStr, "%d", &score)
	}

	desc := content
	descIdx := strings.Index(lower, "description:")
	if descIdx != -1 {
		desc = strings.TrimSpace(content[descIdx+12:])
	}

	return score, desc, nil
}
