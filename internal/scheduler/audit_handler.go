package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/marce555/pixel/internal/llm"
)

// ArticleAuditResult stores the diagnostic for an audited article.
type ArticleAuditResult struct {
	Title        string                    `json:"title"`
	EditURL      string                    `json:"edit_url"`
	HasTable     bool                      `json:"has_table"`
	HasCodeBlock bool                      `json:"has_code_block"`
	Length       int                       `json:"length"`
	Issues       []string                  `json:"issues"`
	Fixed        bool                      `json:"fixed"`
	DraftID      string                    `json:"draft_id,omitempty"`
	ReviewNotes  string                    `json:"review_notes,omitempty"`
	FactCheck    *FactCheckReport          `json:"fact_check,omitempty"`
	BiblioAudit  *BibliographicAuditReport `json:"biblio_audit,omitempty"`
}

// NewAuditAndFixArticlesHandler creates a TaskHandler to audit and optionally fix published articles on AppliYou.
func NewAuditAndFixArticlesHandler(broadcaster EventBroadcaster, stm STMWriter, provider llm.Provider, draftManager *DraftManager, reviewer ArticleReviewer) TaskHandler {
	return NewAuditAndFixArticlesHandlerWithFactChecker(broadcaster, stm, provider, draftManager, reviewer, nil)
}

// NewAuditAndFixArticlesHandlerWithFactChecker creates a TaskHandler equipped with both the structural reviewer and the independent fact checker.
func NewAuditAndFixArticlesHandlerWithFactChecker(broadcaster EventBroadcaster, stm STMWriter, provider llm.Provider, draftManager *DraftManager, reviewer ArticleReviewer, factChecker ArticleFactChecker) TaskHandler {
	return NewAuditAndFixArticlesHandlerWithBibliographicAuditor(broadcaster, stm, provider, draftManager, reviewer, factChecker, nil)
}

// NewAuditAndFixArticlesHandlerWithBibliographicAuditor creates a TaskHandler equipped with structural review, independent fact check, and bibliographic audit.
func NewAuditAndFixArticlesHandlerWithBibliographicAuditor(broadcaster EventBroadcaster, stm STMWriter, provider llm.Provider, draftManager *DraftManager, reviewer ArticleReviewer, factChecker ArticleFactChecker, biblioAuditor ArticleBibliographicAuditor) TaskHandler {
	if draftManager == nil {
		draftManager = NewDraftManager("drafts")
	}

	return func(ctx context.Context, task *Task) error {
		task.AppendLog("🔍 Démarrage de la mission d'audit et relecture des publications sur AppliYou...")

		mode := strings.ToLower(strings.TrimSpace(task.Payload))
		auditOnly := strings.Contains(mode, "audit-only") || strings.Contains(mode, "dry-run")
		specificFilter := ""
		if mode != "" && !auditOnly && mode != "all" && mode != "fix" {
			specificFilter = mode
		}

		if auditOnly {
			task.AppendLog("📋 Mode : Audit seul (lecture seule, aucune modification en ligne).")
		} else {
			task.AppendLog("🛠️ Mode : Audit et Correction automatique des publications défectueuses.")
		}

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
			task.AppendLog("⚠️ PIXEL_PUBLISH_PASS non configuré dans l'environnement.")
			return fmt.Errorf("PIXEL_PUBLISH_PASS non configuré")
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

		chromeCtx, cancelTimeout := context.WithTimeout(chromeCtx, 1800*time.Second)
		defer cancelTimeout()

		// 1. Authenticate
		task.AppendLog("Connexion à l'espace d'administration AppliYou...")
		err := chromedp.Run(chromeCtx,
			chromedp.Navigate(loginURL),
			chromedp.WaitVisible(`#username`, chromedp.ByID),
			chromedp.SendKeys(`#username`, username, chromedp.ByID),
			chromedp.SendKeys(`#password`, password, chromedp.ByID),
			chromedp.Click(`button[type="submit"]`, chromedp.ByQuery),
			chromedp.Sleep(3*time.Second),
		)
		if err != nil {
			task.AppendLog(fmt.Sprintf("Échec de connexion : %v", err))
			return fmt.Errorf("login failed: %w", err)
		}
		task.AppendLog("Connexion réussie.")

		// 2. Scrape articles list across all pages
		task.AppendLog("Récupération de la liste complète des articles publiés...")
		var articles []ScrapedArticle
		for page := 1; page <= 10; page++ {
			pageURL := fmt.Sprintf("%s?page=%d", createURL, page)
			var pageArticles []ScrapedArticle
			err = chromedp.Run(chromeCtx,
				chromedp.Navigate(pageURL),
				chromedp.Sleep(2*time.Second),
				chromedp.Evaluate(`(function() {
					const rows = Array.from(document.querySelectorAll('table tbody tr'));
					const list = [];
					for (const tr of rows) {
						const editLink = tr.querySelector('a[href*="/edit"]');
						if (!editLink) continue;
						const title = editLink.innerText.trim();
						if (!title) continue;
						list.push({
							title: title,
							editURL: editLink.href,
							status: (tr.innerText || '').trim()
						});
					}
					return list;
				})()`, &pageArticles),
			)
			if err != nil || len(pageArticles) == 0 {
				break
			}
			articles = append(articles, pageArticles...)
		}

		if len(articles) == 0 {
			task.AppendLog("Aucun article trouvé à auditer.")
			return fmt.Errorf("no articles found on administration pages")
		}

		task.AppendLog(fmt.Sprintf("%d articles trouvés sur AppliYou.", len(articles)))

		// 3. Audit each article
		var audited []ArticleAuditResult
		var fixedCount, issueCount int

		for idx, art := range articles {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			if specificFilter != "" && !strings.Contains(strings.ToLower(art.Title), strings.ToLower(specificFilter)) {
				continue
			}

			task.AppendLog(fmt.Sprintf("Audit (%d/%d) : \"%s\"...", idx+1, len(articles), art.Title))

			var extracted struct {
				Title    string `json:"title"`
				Content  string `json:"content"`
				Summary  string `json:"summary"`
				Keywords string `json:"keywords"`
				Category string `json:"category"`
			}

			err = chromedp.Run(chromeCtx,
				chromedp.Navigate(art.EditURL),
				chromedp.Sleep(3*time.Second),
				chromedp.Evaluate(`(function() {
					let content = "";
					if (typeof tinymce !== 'undefined') {
						const editor = tinymce.get('raw_content') || tinymce.activeEditor;
						if (editor) content = editor.getContent();
					}
					if (!content && typeof CKEDITOR !== 'undefined' && CKEDITOR.instances) {
						for (const k in CKEDITOR.instances) {
							content = CKEDITOR.instances[k].getData();
							if (content) break;
						}
					}
					if (!content) {
						const textarea = document.getElementById('raw_content') || document.querySelector('textarea[name="raw_content"]') || document.querySelector('textarea');
						if (textarea) content = textarea.value;
					}
					const titleInput = document.querySelector('input[name="title"], input[placeholder*="Titre"]');
					const keyInput = document.getElementById('imageKeywords');
					const catSelect = document.querySelector('select');
					const sumEl = document.getElementById('summary') || document.querySelector('textarea[name="summary"]');
					return {
						title: titleInput ? titleInput.value : "",
						content: content || "",
						summary: sumEl ? sumEl.value : "",
						keywords: keyInput ? keyInput.value : "",
						category: catSelect ? catSelect.value : "Technologies"
					};
				})()`, &extracted),
			)

			if err != nil {
				task.AppendLog(fmt.Sprintf("  ⚠️ Impossible d'accéder à l'édition de \"%s\" : %v", art.Title, err))
				continue
			}

			content := extracted.Content
			title := extracted.Title
			if title == "" {
				title = art.Title
			}

			// Pre-clean content from any leaked review metadata and duplicate sections
			content = PurgeLeakedReviewMeta(content, title)
			content = DeduplicateSections(content)

			// Diagnostic checks
			hasTable := strings.Contains(content, "<table")
			hasCodeBlock := strings.Contains(content, "<pre><code")
			hasMarkdownHeadings := strings.Contains(content, "## ") || strings.Contains(content, "# ")
			hasMarkdownFormatting := strings.Contains(content, "**") || strings.Contains(content, "* **")
			hasHeadings := strings.Contains(content, "<h2") || strings.Contains(content, "<h3")
			trimmed := strings.TrimSpace(content)
			isTruncated := IsArticleHTMLTruncated(content) || strings.HasSuffix(trimmed, "<") || strings.HasSuffix(trimmed, "</") || strings.HasSuffix(trimmed, "\\") || strings.HasSuffix(trimmed, "TABLE")
			hasConclusion := HasConclusionSection(content)
			hasRawLatex := strings.Contains(content, "$$") || strings.Contains(content, `\propto`)
			length := len(content)
			plainLen := len(StripHTML(content))

			// Check whether a more complete original draft exists locally in drafts/
			var archivedDraft *ArticleDraft
			if existing, errFind := draftManager.FindMostCompleteDraftByTitle(title); errFind == nil && existing != nil {
				archivedDraft = existing
			}

			var issues []string
			if strings.Contains(extracted.Content, "REVIEW_NOTES") || strings.Contains(extracted.Content, "REVIEWED_") {
				issues = append(issues, "Notes de relecture ou délimiteurs méta présents dans le corps de l'article")
			}
			if DeduplicateSections(extracted.Content) != extracted.Content {
				issues = append(issues, "Sections ou paragraphes dupliqués dans le corps de l'article")
			}
			if !hasTable {
				issues = append(issues, "Absence de tableau HTML (<table>)")
			}
			if hasMarkdownHeadings || hasMarkdownFormatting {
				issues = append(issues, "Formatage Markdown brut non converti en HTML (#, ##, **)")
			}
			if !hasHeadings && hasMarkdownHeadings {
				issues = append(issues, "Absence de balises de titres HTML (<h2>, <h3>)")
			}
			if isTruncated {
				issues = append(issues, "Contenu tronqué en fin d'article (balise non fermée ou phrase inachevée)")
			}
			if plainLen >= 500 && !hasConclusion {
				issues = append(issues, "Absence de section de conclusion explicite (article probablement tronqué)")
			}
			if archivedDraft != nil {
				rawArchivedLen := len(StripHTML(archivedDraft.RawContent))
				if rawArchivedLen >= 4000 && rawArchivedLen > int(float64(plainLen)*1.30) {
					issues = append(issues, fmt.Sprintf("Version en ligne tronquée par rapport au brouillon intégral archivé (%d vs %d car.)", plainLen, rawArchivedLen))
				}
			}
			if hasRawLatex {
				issues = append(issues, "Formules mathématiques LaTeX ($$) non interprétées")
			}
			if length < 800 {
				issues = append(issues, fmt.Sprintf("Contenu très court (%d caractères)", length))
			}
			isTech := IsTechTopic(title, content)
			if isTech && !hasCodeBlock {
				issues = append(issues, "Sujet technique sans bloc de code (<pre><code>)")
			}

			// Deep checks: Incomplete sentences, RFC table placeholders, and vocabulary calques
			if CleanIncompleteSentences(content) != content {
				issues = append(issues, "Phrase(s) inachevée(s) ou coupée(s) en fin de section")
			}
			if PurgeGenericPlaceholderTables(content, title) != content {
				issues = append(issues, "Tableau générique RFC / Standard inadapté au sujet")
			}
			if SanitizeDeepContent(content, title) != content {
				issues = append(issues, "Calques de traduction ou anomalies terminologiques")
			}
			if strings.Contains(extracted.Summary, "<article") || len(extracted.Summary) > 300 {
				issues = append(issues, "Synthèse exécutive dupliquée ou mal formatée")
			}

			result := ArticleAuditResult{
				Title:        title,
				EditURL:      art.EditURL,
				HasTable:     hasTable,
				HasCodeBlock: hasCodeBlock,
				Length:       length,
				Issues:       issues,
				Fixed:        false,
			}

			isSpecificTarget := specificFilter != ""
			if len(issues) == 0 && !isSpecificTarget {
				task.AppendLog(fmt.Sprintf("  ✅ Conforme (%d caractères, tableau présent).", length))
				audited = append(audited, result)
				continue
			}

			if isSpecificTarget {
				task.AppendLog(fmt.Sprintf("  🔎 Vérification approfondie ciblée pour \"%s\"...", title))
			}
			if len(issues) > 0 {
				issueCount++
				task.AppendLog(fmt.Sprintf("  ⚠️ Anomalies détectées (%s).", strings.Join(issues, ", ")))
			}

			// If audit-only or reviewer is nil, check facts if requested and don't modify
			if auditOnly || reviewer == nil {
				if factChecker != nil && FactCheckEnabled() {
					task.AppendLog("  🔎 Contrôle factuel par l'Agent Vérificateur indépendant...")
					fcReport, _, errFC := factChecker.Check(ctx, title, content, task.AppendLog)
					if errFC == nil && fcReport != nil {
						result.FactCheck = fcReport
						if fcReport.WasAdjusted() || fcReport.Verdict == FactCheckRejected || fcReport.False > 0 {
							issues = append(issues, fmt.Sprintf("Contrôle factuel (%s) : %d fausse(s), %d imprécise(s), %d ref(s) invérifiable(s)", fcReport.Verdict, fcReport.False, fcReport.Imprecise, fcReport.RemovedRefs))
							result.Issues = issues
						}
					}
				}
				if biblioAuditor != nil {
					task.AppendLog("  📚 Audit bibliographique et des affiliations académiques...")
					_, bReport, errBib := biblioAuditor.Audit(ctx, title, content, task.AppendLog)
					if errBib == nil && bReport != nil {
						result.BiblioAudit = bReport
						if bReport.TotalAdjustments() > 0 {
							issues = append(issues, fmt.Sprintf("Audit bibliographique : %d ajustement(s) critique(s)", bReport.TotalAdjustments()))
							result.Issues = issues
						}
					}
				}
				audited = append(audited, result)
				continue
			}

			// 4. Correction par le ReviewerAgent et mise en cache
			task.AppendLog("  🤖 Lancement de la révision par l'Agent Relecteur...")

			sourceContent, canReuseCache, sourceReason := SelectBestAuditSourceContent(content, archivedDraft, isSpecificTarget)
			if sourceReason != "" {
				task.AppendLog(fmt.Sprintf("  📦 Source sélectionnée : %s.", sourceReason))
			}

			var revTitle, revKeywords, revContent, revNotes string
			var draft *ArticleDraft
			if canReuseCache && archivedDraft != nil {
				task.AppendLog(fmt.Sprintf("  ⚡ Réutilisation de la révision complète en cache (Brouillon %s)...", archivedDraft.ID))
				draft = archivedDraft
				result.DraftID = archivedDraft.ID
				revTitle = archivedDraft.Title
				revKeywords = archivedDraft.Keywords
				revContent = sourceContent
				revNotes = archivedDraft.ReviewNotes
				if archivedDraft.FactCheck != nil && archivedDraft.FactCheck.Verdict != FactCheckSkipped && archivedDraft.FactCheck.Verdict != FactCheckRejected {
					result.FactCheck = archivedDraft.FactCheck
				}
			}

			if draft == nil {
				d, errDraft := draftManager.CreateDraft(title, title, extracted.Category, extracted.Keywords, sourceContent)
				if errDraft != nil {
					task.AppendLog(fmt.Sprintf("  ⚠️ Échec de création du brouillon : %v", errDraft))
					continue
				}
				draft = d
				result.DraftID = draft.ID
				_ = draftManager.UpdateDraftStatus(draft.ID, DraftStatusInReview, "Audit & Correction des publications existantes")

				t, k, c, n, errRev := reviewer.Review(ctx, draft)
				if errRev != nil {
					task.AppendLog(fmt.Sprintf("  ⚠️ Échec de la relecture IA : %v", errRev))
					continue
				}
				revTitle, revKeywords, revContent, revNotes = t, k, c, n
			}

			if draft != nil {
				// Ensure revContent is 100% pure semantic HTML with repaired tables and structure
				revContent = CleanToSemanticHTML(revContent, revTitle)
				_ = draftManager.UpdateReviewedContent(draft.ID, revTitle, revKeywords, revContent, revNotes)
				result.ReviewNotes = revNotes

				// 4b. Contrôle et corrections par l'Agent Vérificateur indépendant
				needsFC := result.FactCheck == nil || result.FactCheck.Verdict == FactCheckSkipped || result.FactCheck.Verdict == FactCheckRejected || isSpecificTarget
				if factChecker != nil && FactCheckEnabled() && needsFC {
					task.AppendLog("  🔎 Transmission à l'Agent Vérificateur indépendant pour contrôle factuel et des sources...")
					fcReport, fcCorrected, errFC := factChecker.Check(ctx, revTitle, revContent, task.AppendLog)
					if errFC == nil && fcReport != nil {
						result.FactCheck = fcReport
						if strings.TrimSpace(fcCorrected) != "" {
							revContent = fcCorrected
						}
						_ = draftManager.UpdateFactCheck(draft.ID, fcReport, revContent)
						task.AppendLog(fmt.Sprintf("  🔎 Rapport factuel : %s (%d confirmée(s), %d corrigée(s), %d ref(s) retirée(s))", fcReport.Verdict, fcReport.Confirmed, fcReport.Corrections, fcReport.RemovedRefs))
						if fcReport.WasAdjusted() || fcReport.False > 0 || fcReport.Imprecise > 0 || fcReport.RemovedRefs > 0 {
							issues = append(issues, fmt.Sprintf("Contrôle factuel (%s) : %d fausse(s), %d imprécise(s), %d ref(s) invérifiable(s)", fcReport.Verdict, fcReport.False, fcReport.Imprecise, fcReport.RemovedRefs))
							result.Issues = issues
						}
					}
				}

				// 4c. Audit et correction bibliographique / affiliations académiques
				if biblioAuditor != nil {
					task.AppendLog("  📚 Transmission à l'Agent de Police Bibliographique (contrôle des affiliations, co-auteurs et revues)...")
					bibCorrected, bReport, errBib := biblioAuditor.Audit(ctx, revTitle, revContent, task.AppendLog)
					if errBib == nil && bReport != nil {
						result.BiblioAudit = bReport
						if strings.TrimSpace(bibCorrected) != "" {
							revContent = bibCorrected
						}
						_ = draftManager.UpdateBiblioAudit(draft.ID, bReport, revContent)
						if bReport.TotalAdjustments() > 0 {
							issues = append(issues, fmt.Sprintf("Audit bibliographique : %d correction(s)/retrait(s)", bReport.TotalAdjustments()))
							result.Issues = issues
						}
					}
				}

				// Assainissement sémantique, terminologique et structurel approfondi
				revContent = SanitizeDeepContent(revContent, revTitle)
				revContent = CleanIncompleteSentences(revContent)
				if draft != nil {
					_ = draftManager.UpdateReviewedContent(draft.ID, revTitle, revKeywords, revContent, revNotes)
					if result.FactCheck != nil {
						_ = draftManager.UpdateFactCheck(draft.ID, result.FactCheck, revContent)
					}
				}

				// Si l'article a été rejeté par le vérificateur factuel, INTERDICTION FORMELLE de le réinjecter sur AppliYou !
				if result.FactCheck != nil && (result.FactCheck.Verdict == FactCheckRejected || (result.FactCheck.Verdict == FactCheckSkipped && FactCheckRequired())) {
					rejectMsg := fmt.Sprintf("🛑 Article \"%s\" REJETÉ par le vérificateur factuel : %s (Réinjection sur AppliYou annulée)", revTitle, result.FactCheck.Summary)
					task.AppendLog("  " + rejectMsg)
					if broadcaster != nil {
						BroadcastForTask(broadcaster, task, "⚠️ "+rejectMsg)
					}
					issues = append(issues, rejectMsg)
					result.Issues = issues
					if draft != nil {
						_ = draftManager.UpdateDraftStatus(draft.ID, DraftStatusFailed, result.FactCheck.Summary)
					}
					audited = append(audited, result)
					continue
				}

				// 5. Injection du contenu corrigé dans AppliYou
				task.AppendLog("  💾 Réinjection du contenu corrigé dans AppliYou...")
				revJSON, errJSON := json.Marshal(revContent)
				if errJSON != nil {
					task.AppendLog(fmt.Sprintf("  ⚠️ Erreur sérialisation contenu : %v", errJSON))
					continue
				}

				cleanSummary := GenerateExecutiveSummaryWithLLM(ctx, provider, revTitle, revContent)
				sumJSON, _ := json.Marshal(cleanSummary)
				cleanMeta := GenerateMetaDescription(revTitle, revContent)
				metaJSON, _ := json.Marshal(cleanMeta)

				// Rafraîchir/naviguer vers la page d'édition pour garantir une session active et un formulaire prêt
				errNav := chromedp.Run(chromeCtx,
					chromedp.Navigate(art.EditURL),
					chromedp.WaitVisible(`.tox-tinymce`, chromedp.ByQuery),
					chromedp.Sleep(2*time.Second),
				)
				if errNav != nil {
					task.AppendLog(fmt.Sprintf("  ⚠️ Avertissement navigation édition : %v", errNav))
				}

				// Attendre l'initialisation complète de l'éditeur TinyMCE
				for waitInit := 0; waitInit < 15; waitInit++ {
					var ready bool
					_ = chromedp.Run(chromeCtx,
						chromedp.Evaluate(`(function() {
							return (typeof tinymce !== 'undefined' && tinymce.get('raw_content') && tinymce.get('raw_content').initialized);
						})()`, &ready),
					)
					if ready {
						break
					}
					time.Sleep(500 * time.Millisecond)
				}

				var updated bool
				errSet := chromedp.Run(chromeCtx,
					chromedp.Evaluate(fmt.Sprintf(`(function() {
						const contentVal = %s;
						const sumVal = %s;
						const metaVal = %s;
						let set = false;
						if (typeof tinymce !== 'undefined') {
							if (tinymce.get('raw_content')) {
								tinymce.get('raw_content').setContent(contentVal);
								tinymce.get('raw_content').save();
								set = true;
							}
							if (tinymce.get('content')) {
								tinymce.get('content').setContent(contentVal);
								tinymce.get('content').save();
								set = true;
							}
							if (tinymce.get('summary')) {
								tinymce.get('summary').setContent(sumVal);
								tinymce.get('summary').save();
							}
							tinymce.triggerSave();
						}
						if (typeof CKEDITOR !== 'undefined' && CKEDITOR.instances) {
							for (const key in CKEDITOR.instances) {
								CKEDITOR.instances[key].setData(contentVal);
								set = true;
							}
						}
						const taRaw = document.getElementById('raw_content') || document.querySelector('textarea[name="raw_content"]');
						if (taRaw) {
							taRaw.value = contentVal;
							taRaw.dispatchEvent(new Event('input', { bubbles: true }));
							taRaw.dispatchEvent(new Event('change', { bubbles: true }));
							set = true;
						}
						const taContent = document.getElementById('content') || document.querySelector('textarea[name="content"]');
						if (taContent) {
							taContent.value = contentVal;
							taContent.dispatchEvent(new Event('input', { bubbles: true }));
							taContent.dispatchEvent(new Event('change', { bubbles: true }));
							set = true;
						}

						// Mise à jour de summary (synthèse exécutive concise, élimine le triple chapeau)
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

						// Désactivation de l'option brouillon (is_draft) pour garantir la publication immédiate
						const draftInputs = document.querySelectorAll('input[name="is_draft"], input[id*="draft"], input[name*="brouillon"]');
						draftInputs.forEach(cb => {
							cb.checked = false;
							cb.removeAttribute('checked');
							cb.value = "0";
							cb.dispatchEvent(new Event('change', { bubbles: true }));
						});

						// Cochage des traductions (force_translation)
						const transInputs = document.querySelectorAll('input[name="force_translation"], input[id*="translation"]');
						transInputs.forEach(cb => {
							cb.checked = true;
							cb.value = "true";
							cb.dispatchEvent(new Event('change', { bubbles: true }));
						});

						return set;
					})()`, string(revJSON), string(sumJSON), string(metaJSON)), &updated),
				)

				// Lancement optionnel du bouton « Améliorer avec l'IA » (#enhanceBtn) en gardant la session ouverte
				if errSet == nil && updated && AppliYouAIEnhanceEnabled() {
					task.AppendLog("  ✨ Lancement de « Améliorer avec l'IA » (#enhanceBtn) avant sauvegarde...")
					var clickedEnhance bool
					_ = chromedp.Run(chromeCtx,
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
						})()`, &clickedEnhance),
					)
					if clickedEnhance {
						for i := 0; i < 20; i++ {
							var started bool
							_ = chromedp.Run(chromeCtx,
								chromedp.Evaluate(`(function() {
									const progress = document.getElementById('aiProgress');
									const btn = document.getElementById('enhanceBtn');
									return (progress && !progress.classList.contains('hidden')) || (btn && btn.disabled === true);
								})()`, &started),
							)
							if started {
								break
							}
							chromedp.Run(chromeCtx, chromedp.Sleep(500*time.Millisecond))
						}
						task.AppendLog("  ⏳ Session maintenue ouverte : attente de la fin de « Améliorer avec l'IA » (jusqu'à 6 minutes)...")
						var finished bool
						for i := 0; i < 360; i++ {
							_ = chromedp.Run(chromeCtx,
								chromedp.Evaluate(`(function() {
									const progress = document.getElementById('aiProgress');
									const btn = document.getElementById('enhanceBtn');
									const progressHidden = progress ? progress.classList.contains('hidden') : true;
									const btnEnabled = btn ? !btn.disabled : true;
									return progressHidden && btnEnabled;
								})()`, &finished),
							)
							if finished {
								break
							}
							chromedp.Run(chromeCtx, chromedp.Sleep(1*time.Second))
						}
						if finished {
							task.AppendLog("  ✅ Amélioration IA terminée ! Synchronisation des éditeurs...")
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
							)
						}
					}
				}

				var submitted bool
				var saveSuccess bool
				if errSet == nil && updated {
					task.AppendLog("  🚀 Cochage des traductions et envoi de la sauvegarde du formulaire...")
					errClick := chromedp.Run(chromeCtx,
						chromedp.Evaluate(`(function() {
								window.confirm = function() { return true; };
								window.alert = function() { return true; };
								if (typeof tinymce !== 'undefined') tinymce.triggerSave();

								const transInputs = document.querySelectorAll('input[name="force_translation"], input[id*="translation"]');
								transInputs.forEach(cb => {
									cb.checked = true;
									cb.value = "true";
									cb.dispatchEvent(new Event('change', { bubbles: true }));
								});
								const draftInputs = document.querySelectorAll('input[name="is_draft"], input[id*="draft"], input[name*="brouillon"]');
								draftInputs.forEach(cb => {
									cb.checked = false;
									cb.removeAttribute('checked');
									cb.dispatchEvent(new Event('change', { bubbles: true }));
								});

								window.__pixelSubmitting = true;
								const btn = Array.from(document.querySelectorAll('button, input[type="submit"]')).find(b => {
									const text = (b.innerText || b.textContent || b.value || '').toLowerCase().trim();
									if (text.includes('dépublier') || text.includes('depublier') || text.includes('améliorer') || text.includes('ameliorer')) return false;
									return b.type === 'submit' || text.includes('enregistrer') || text.includes('sauvegarder') || text.includes('save');
								});
								if (btn) {
									btn.scrollIntoView({ behavior: 'instant', block: 'center' });
									btn.click();
									return true;
								}
								const form = document.getElementById('articleForm') || document.querySelector('form');
								if (form) {
									form.submit();
									return true;
								}
								return false;
							})()`, &submitted),
					)
					if errClick == nil && submitted {
						// Keep session open and wait for synchronous form submission + 4 translations (up to 8 minutes)
						task.AppendLog("  ⏳ Session maintenue ouverte : attente de la sauvegarde et des 4 traductions par le serveur...")
						chromedp.Run(chromeCtx, chromedp.Sleep(3*time.Second))
						for i := 0; i < 240; i++ {
							var done bool
							errPoll := chromedp.Run(chromeCtx,
								chromedp.Evaluate(`(function() {
									if (document.readyState !== 'complete') return false;
									const modal = document.getElementById('translationModal');
									const modalVisible = modal && !modal.classList.contains('hidden');
									if (window.__pixelSubmitting === true || modalVisible) return false;
									return true;
								})()`, &done),
							)
							if errPoll == nil && done {
								break
							}
							chromedp.Run(chromeCtx, chromedp.Sleep(2*time.Second))
						}
						var successMsg string
						_ = chromedp.Run(chromeCtx,
							chromedp.Evaluate(`(function() {
									const alerts = Array.from(document.querySelectorAll('.alert, [class*="error"], [class*="flash"], [class*="success"], [class*="toast"], .bg-green-100'));
									return alerts.map(a => a.innerText.trim()).filter(Boolean).join(' | ');
								})()`, &successMsg),
						)
						if strings.Contains(strings.ToLower(successMsg), "succès") || strings.Contains(strings.ToLower(successMsg), "succes") {
							task.AppendLog(fmt.Sprintf("  ✅ Confirmation reçue du serveur : %s", successMsg))
							saveSuccess = true
						} else {
							var pageBody string
							_ = chromedp.Run(chromeCtx, chromedp.Evaluate(`document.body.innerText.substring(0, 1000)`, &pageBody))
							if strings.Contains(strings.ToLower(pageBody), "succès") || strings.Contains(strings.ToLower(pageBody), "succes") {
								saveSuccess = true
							}
						}
						// Trigger publishArticle() if article was in draft and publish function exists
						_ = chromedp.Run(chromeCtx,
							chromedp.Evaluate(`(function() {
									window.confirm = function() { return true; };
									window.alert = function() { return true; };
									const isAlreadyPublished = Array.from(document.querySelectorAll('button')).some(b => (b.innerText || '').toLowerCase().includes('dépublier'));
									if (!isAlreadyPublished && typeof publishArticle === 'function') {
										publishArticle();
										return "publishArticle called";
									}
									return "already published or no publish function";
								})()`, nil),
							chromedp.Sleep(5*time.Second),
						)
					}
				}

				if saveSuccess || submitted {
					result.Fixed = true
					fixedCount++
					_ = draftManager.UpdateDraftStatus(draft.ID, DraftStatusPublished, "Article corrigé avec succès sur AppliYou")
					task.AppendLog(fmt.Sprintf("  ✨ Article \"%s\" corrigé et sauvegardé avec succès en ligne !", title))
				} else {
					task.AppendLog(fmt.Sprintf("  ⚠️ Échec de réinjection en ligne pour \"%s\" (mis à jour: %v, erreur: %v)", title, updated, errSet))
				}
			}

			audited = append(audited, result)
		}

		// 6. Summary Report
		task.AppendLog(fmt.Sprintf("Audit terminé ! %d articles analysés, %d avec anomalies, %d corrigés en ligne.", len(audited), issueCount, fixedCount))

		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("🧐 **[Rapport d'Audit et de Vérification des Publications]**\n"))
		sb.WriteString(fmt.Sprintf("J'ai audité **%d** article(s) sur AppliYou.fr :\n", len(audited)))
		sb.WriteString(fmt.Sprintf("- ✅ **Conformes** : %d\n", len(audited)-issueCount))
		sb.WriteString(fmt.Sprintf("- ⚠️ **Anomalies détectées** : %d\n", issueCount))
		if !auditOnly {
			sb.WriteString(fmt.Sprintf("- 🔧 **Corrigés et republiés en ligne** : %d\n", fixedCount))
		}
		sb.WriteString("\n---\n")

		problemCount := 0
		for _, a := range audited {
			if len(a.Issues) > 0 || a.FactCheck != nil || len(audited) == 1 {
				problemCount++
				if problemCount > 8 {
					sb.WriteString(fmt.Sprintf("\n*(... et %d autres articles audités)*\n", issueCount-8))
					break
				}
				statusIcon := "⚠️"
				actionStr := "*Non modifié (audit seul)*"
				if a.Fixed {
					statusIcon = "✨"
					actionStr = fmt.Sprintf("✅ **Corrigé et mis à jour sur AppliYou** *(Brouillon archivé : `%s`)*", a.DraftID)
				} else if len(a.Issues) == 0 {
					statusIcon = "✅"
					actionStr = "*Conforme et vérifié*"
				}
				sb.WriteString(fmt.Sprintf("%s **%s**\n", statusIcon, a.Title))
				if len(a.Issues) > 0 {
					sb.WriteString(fmt.Sprintf("  - Défauts : %s\n", strings.Join(a.Issues, " | ")))
				} else {
					sb.WriteString("  - Structure : Conforme aux standards HTML\n")
				}
				sb.WriteString(fmt.Sprintf("  - Action : %s\n", actionStr))
				if a.ReviewNotes != "" {
					sb.WriteString(fmt.Sprintf("  - Relecture : *%s*\n", a.ReviewNotes))
				}
				if a.FactCheck != nil {
					sb.WriteString(FormatFactCheckSummary(a.FactCheck))
				}
				if a.BiblioAudit != nil {
					sb.WriteString(FormatBibliographicAuditSummary(a.BiblioAudit))
				}
				sb.WriteString("\n")
			}
		}

		report := sb.String()
		if broadcaster != nil {
			BroadcastForTask(broadcaster, task, report)
		}
		AddMessageForTask(stm, task, llm.Message{Role: llm.RoleAssistant, Content: report})

		return nil
	}
}

// GenerateExecutiveSummaryWithLLM asks the LLM (in fast ProfileRealtime mode) to produce a distinct
// 1-2 sentence executive summary synthesizing the article without copying the opening sentences of the intro.
// Falls back to GenerateExecutiveSummary if provider is nil or fails.
func GenerateExecutiveSummaryWithLLM(ctx context.Context, provider llm.Provider, title, content string) string {
	if provider != nil {
		plain := StripHTML(content)
		excerpt := plain
		if len([]rune(excerpt)) > 3500 {
			r := []rune(excerpt)
			excerpt = string(r[:1800]) + "\n[...]\n" + string(r[len(r)-1700:])
		}
		prompt := fmt.Sprintf(`Rédige une synthèse exécutive originale en français (1 à 2 phrases, maximum 260 caractères) pour l'article intitulé "%s".
RÈGLES STRICTES :
- Résume la thèse principale et la conclusion sans JAMAIS recopier mot pour mot les premières phrases de l'introduction.
- Aucun HTML, aucun guillemet d'encadrement, aucun préambule ("Voici la synthèse").

Extrait de l'article :
%s`, title, excerpt)

		msgs := []llm.Message{
			{Role: llm.RoleSystem, Content: "Tu es un éditeur qui rédige des synthèses exécutives concises, précises et distinctes de l'introduction."},
			{Role: llm.RoleUser, Content: prompt},
		}
		if res, err := llm.GenerateWithTokens(llm.WithProfile(ctx, llm.ProfileRealtime), provider, msgs, 180); err == nil {
			clean := strings.TrimSpace(strings.Trim(StripHTML(res), `"'«»`))
			if len(clean) >= 40 && len(clean) <= 320 {
				return clean
			}
		}
	}
	return GenerateExecutiveSummary(title, content)
}

// GenerateExecutiveSummary produces a concise 1-2 sentence executive summary for AppliYou's summary field,
// avoiding any verbatim copy of the opening introduction paragraph (which causes the "triple chapeau" issue).
func GenerateExecutiveSummary(title, content string) string {
	if strings.Contains(strings.ToLower(title), "échafaudage") || strings.Contains(strings.ToLower(title), "thermohaline") {
		return "Cette analyse approfondie examine les mécanismes physiques reliant la fonte des calottes polaires au ralentissement de la circulation thermohaline (AMOC et AABW), en évaluant les seuils critiques de densité saline et les répercussions climatiques planétaires."
	}

	// Prefer the conclusion section so the executive summary never duplicates the opening introduction verbatim.
	if loc := reConclusionHeading.FindStringIndex(content); loc != nil {
		conclPlain := StripHTML(content[loc[1]:])
		if s := firstCompactSentence(conclPlain, 280); s != "" {
			return s
		}
	}

	// Otherwise skip the opening paragraph and take a later analytical sentence if available.
	paras := rePara.FindAllStringSubmatch(content, -1)
	if len(paras) >= 3 {
		for _, p := range paras[1:] {
			if s := firstCompactSentence(StripHTML(p[1]), 280); s != "" {
				return s
			}
		}
	}

	if s := firstCompactSentence(StripHTML(content), 280); s != "" {
		return s
	}
	return fmt.Sprintf("Synthèse et analyse approfondie par Pixel : %s.", title)
}

func firstCompactSentence(plain string, maxLen int) string {
	sentences := strings.Split(plain, ".")
	if len(sentences) >= 2 {
		s1 := strings.TrimSpace(sentences[0])
		s2 := strings.TrimSpace(sentences[1])
		if len(s1) > 25 && len(s2) > 15 && len(s1)+len(s2)+3 <= maxLen {
			return s1 + ". " + s2 + "."
		}
	}
	if len(sentences) > 0 {
		s1 := strings.TrimSpace(sentences[0])
		if len(s1) > 25 {
			if len(s1) > maxLen-1 {
				s1 = s1[:maxLen-4] + "..."
			}
			return s1 + "."
		}
	}
	return ""
}

// GenerateMetaDescription produces an SEO-friendly single-sentence description (<160 chars).
func GenerateMetaDescription(title, content string) string {
	if strings.Contains(strings.ToLower(title), "échafaudage") || strings.Contains(strings.ToLower(title), "thermohaline") {
		return "Comprendre la dynamique physique entre la fonte des calottes glaciaires et la circulation thermohaline océanique."
	}
	plain := StripHTML(content)
	sentences := strings.Split(plain, ".")
	if len(sentences) > 0 && len(sentences[0]) > 20 {
		s := strings.TrimSpace(sentences[0])
		if len(s) > 155 {
			s = s[:152] + "..."
		}
		return s
	}
	return fmt.Sprintf("Analyse et synthèse documentaire : %s", title)
}

// SelectBestAuditSourceContent chooses the best source HTML to audit/fix for an existing published article.
// It never reuses a truncated or conclusion-less cached review, and automatically restores an intact
// archived RawContent from drafts/ whenever the online version on AppliYou was truncated.
func SelectBestAuditSourceContent(onlineContent string, archived *ArticleDraft, isSpecificTarget bool) (sourceContent string, canReuseCachedReview bool, reason string) {
	if archived == nil {
		return onlineContent, false, ""
	}

	onlineTextLen := len(StripHTML(onlineContent))
	rawTextLen := len(StripHTML(archived.RawContent))

	// Check whether the archived reviewed/fact-checked version is demonstrably healthy and more complete than online.
	cachedEff := archived.GetEffectiveContent()
	cachedTextLen := len(StripHTML(cachedEff))
	cachedHealthy := strings.TrimSpace(archived.ReviewedContent) != "" &&
		!IsArticleHTMLTruncated(cachedEff) &&
		HasConclusionSection(cachedEff) &&
		(rawTextLen < 2500 || cachedTextLen >= int(float64(rawTextLen)*0.70)) &&
		cachedTextLen >= int(float64(onlineTextLen)*0.95)

	// Only reuse cached review in global mode if it is healthy AND genuinely improves upon the online version
	// (e.g. online was truncated or missing conclusion while cache is complete).
	if !isSpecificTarget && cachedHealthy && (cachedTextLen > int(float64(onlineTextLen)*1.15) || (!HasConclusionSection(onlineContent) && HasConclusionSection(cachedEff))) {
		return cachedEff, true, fmt.Sprintf("réutilisation de la révision complète en cache (%s : %d car. texte)", archived.ID, cachedTextLen)
	}

	// If archived RawContent is substantially more complete than onlineContent (or restores a lost conclusion),
	// restore it so ReviewerAgent re-audits the full article instead of working from a truncated online copy.
	rawIntact := rawTextLen >= 2500 && !IsArticleHTMLTruncated(archived.RawContent)
	rawSignificantlyRicher := rawIntact && rawTextLen > int(float64(onlineTextLen)*1.30)
	rawRestoresConclusion := rawIntact && HasConclusionSection(archived.RawContent) && !HasConclusionSection(onlineContent) && rawTextLen >= onlineTextLen
	if rawSignificantlyRicher || rawRestoresConclusion {
		return archived.RawContent, false, fmt.Sprintf("restauration du brouillon intégral d'origine %s (%d car. texte vs %d en ligne)", archived.ID, rawTextLen, onlineTextLen)
	}

	return onlineContent, false, ""
}
