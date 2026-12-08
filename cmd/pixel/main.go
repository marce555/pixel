package main

import (
	"bufio"
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/marce555/pixel/internal/agent"
	"github.com/marce555/pixel/internal/api"
	"github.com/marce555/pixel/internal/deltatracker"
	"github.com/marce555/pixel/internal/llm"
	"github.com/marce555/pixel/internal/memory"
	"github.com/marce555/pixel/internal/resourceagent"
	"github.com/marce555/pixel/internal/scheduler"
	"github.com/marce555/pixel/internal/skills"
	"github.com/marce555/pixel/internal/timeagent"
	"github.com/marce555/pixel/internal/voice"
)

func loadEnv() {
	file, err := os.Open(".env")
	if err != nil {
		return
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) == 2 {
			key := strings.TrimSpace(parts[0])
			val := strings.TrimSpace(parts[1])
			val = strings.Trim(val, `"'`)
			os.Setenv(key, val)
		}
	}
}

func main() {
	loadEnv()
	fmt.Println("Initialisation de Pixel, le compagnon conscient...")
	resourceagent.AddLiveLog("Système", "Initialisation du Cerveau de Pixel...")
	ctx := context.Background()

	// 1. Init Memory Subsystem
	coreMem := memory.NewCoreMemory("pixel_core_memory.json")
	stm := memory.NewSTM(20) // Limite de 20 messages (10 échanges complets) avant déclenchement du sommeil
	ltm := memory.NewLTM()
	projectManager := memory.NewProjectManager("active_project.mp")

	// 2. Init Multi-Accelerator LLM Providers + Dynamic LLMRouter (Qwen4-35B-A3B <-> Qwen3.5-9B)
	llmSettings := coreMem.GetLLMSettings()

	// Preserve clean Qwen3.5 fallback URL/model even if LocalBaseURL was last switched to Qwen4 (:52627)
	qwen35URL := llmSettings.LocalBaseURL
	qwen35Model := llmSettings.LocalModel
	if strings.Contains(qwen35URL, "52627") || strings.Contains(strings.ToLower(qwen35Model), "qwen4") {
		qwen35URL = "http://127.0.0.1:52625/v1"
		qwen35Model = "qwen3.5:9b"
	}
	llmRouter := llm.NewLLMRouter(coreMem.GetActiveLLMProfile(), llm.DefaultProfiles(qwen35URL, qwen35Model))
	llmRouter.OnLog = resourceagent.AddLiveLog
	activeCfg := llmRouter.ActiveProfileConfig()

	// Primary Chat & Vision Provider -> Dynamic LLMRouter (RTX 5060 CUDA :52625 Qwen3.5 ou :52627 Qwen4)
	adaptiveProvider := llm.NewAdaptiveProvider(
		llmSettings.ActiveMode,
		llmSettings.CloudAPIKey,
		llmSettings.CloudBaseURL,
		llmSettings.CloudModel,
		activeCfg.BaseURL,
		activeCfg.Model,
	)
	adaptiveProvider.SetLocalRouter(llmRouter)
	// Réserver le slot 0 de Qwen4 exclusivement au chat interactif afin que son KV-cache
	// ne soit jamais évincé par les agents de fond (slot 1).
	adaptiveProvider.SetDefaultSlotID(llm.SlotChat)
	provider := adaptiveProvider

	// Fast Parallel Router & Heavy Background Agents -> iGPU AMD Radeon 890M (Vulkan0, port 18081)
	// Lorsque Qwen4 est actif avec PIXEL_QWEN4_PAUSE_VULKAN=true, igpuProvider bascule dynamiquement
	// sur llmRouter afin de libérer ~4-5 Go de RAM système sans conserver deux modèles en mémoire.
	igpuBaseURL := os.Getenv("PIXEL_IGPU_URL")
	if igpuBaseURL == "" {
		igpuBaseURL = "http://127.0.0.1:18081/v1"
	}
	igpuModel := os.Getenv("PIXEL_IGPU_MODEL")
	if igpuModel == "" {
		igpuModel = "qwen3.5:9b"
	}
	igpuProvider := llm.NewAdaptiveProvider(
		"local",
		llmSettings.CloudAPIKey,
		llmSettings.CloudBaseURL,
		llmSettings.CloudModel,
		igpuBaseURL,
		igpuModel,
	)
	igpuProvider.SetLocalFallback(activeCfg.BaseURL, activeCfg.Model)
	igpuProvider.SetDefaultSlotID(llm.SlotBackground)
	if llmRouter.ActiveProfileID() == llm.ProfileIDQwen4 && llmRouter.PauseVulkanOnQwen4 {
		igpuProvider.SetLocalRouter(llmRouter)
	}

	// Continuous Cognitive Subconscious Agents -> NPU AMD Ryzen AI XDNA 2 (FastFlowLM, port 18082)
	npuBaseURL := os.Getenv("PIXEL_NPU_URL")
	if npuBaseURL == "" {
		npuBaseURL = "http://127.0.0.1:18082/v1"
	}
	npuModel := os.Getenv("PIXEL_NPU_MODEL")
	if npuModel == "" {
		npuModel = "qwen3.5:2b"
	}
	npuProvider := llm.NewAdaptiveProvider(
		"local",
		llmSettings.CloudAPIKey,
		llmSettings.CloudBaseURL,
		llmSettings.CloudModel,
		npuBaseURL,
		npuModel,
	)
	npuProvider.SetDefaultSlotID(llm.SlotBackground)
	if llmRouter.ActiveProfileID() == llm.ProfileIDQwen4 && llmRouter.PauseVulkanOnQwen4 {
		// Vulkan (:18081) est volontairement en pause sous Qwen4 : replier le NPU directement sur llmRouter (:52627)
		// pour éviter les retries connection refused en boucle sur :18081.
		npuProvider.SetLocalFallback(activeCfg.BaseURL, activeCfg.Model)
	} else {
		npuProvider.SetLocalFallback(igpuBaseURL, igpuModel)
	}

	// 3. Init Sub-Agents (Offloaded to NPU / iGPU so primary dGPU stays 100% free for user chat)
	rAgent := resourceagent.NewResourceAgent(stm)
	profiler := agent.NewProfilingAgent(npuProvider, coreMem)
	projectAgent := agent.NewProjectAgent(npuProvider, projectManager)

	// 4. Init SleepManager and start background loop (NPU)
	sleepManager := agent.NewSleepManager(stm, ltm, coreMem, rAgent, profiler, npuProvider)
	sleepManager.Start(ctx)

	// 5. Init Web Agent, EventHub, Tasks Scheduler and Thought Stream
	webAgent := agent.NewWebAgent()
	eventHub := api.NewEventHub()
	taskScheduler := scheduler.NewScheduler()
	taskScheduler.SetBroadcaster(eventHub)

	// VoiceManager for TTS and Radio DJ announcements
	voiceMgr, err := voice.NewVoiceManager()
	if err != nil {
		fmt.Printf("[Main] Avertissement initialisation VoiceManager : %v\n", err)
	} else {
		taskScheduler.SetVoiceSpeaker(voiceMgr)
	}

	vbSettings := coreMem.GetVoiceBridgeSettings()
	vbCfg := voice.DefaultBridgeConfig()
	vbCfg.Enabled = vbSettings.Enabled
	vbCfg.BaseThreshold = time.Duration(vbSettings.ThresholdMs) * time.Millisecond
	vbCfg.AdaptiveExtra = time.Duration(vbSettings.AdaptiveExtraMs) * time.Millisecond
	vbCfg.PreCacheAudio = false
	var voiceSynth voice.AudioSynthesizer
	if voiceMgr != nil {
		voiceSynth = voiceMgr
	}
	voiceBridge := voice.NewVoiceBridgeManager(vbCfg, voiceSynth)
	_ = os.MkdirAll("sounds", 0755)
	_ = os.WriteFile("sounds/thinking_alert.wav", voice.BuildThinkingAlertWAV(), 0644)

	webResearcher := agent.NewWebResearcherAgent(igpuProvider, webAgent)
	sysadminAgent := agent.NewSysadminAgent(igpuProvider)

	draftManager := scheduler.NewDraftManager("drafts")

	// Dedicated Task Providers (Publications, Independent Validation/Review, and Code/Skills)
	// Supports 1min.AI multi-LLMs with automatic local fallback to iGPU/dGPU
	publishProvider := llm.NewTaskAdaptiveProvider(
		llmSettings.PublishBaseURL,
		llmSettings.PublishModel,
		llmSettings.ResolveAPIKeyForURL(llmSettings.PublishBaseURL),
		igpuBaseURL,
		igpuModel,
	)
	publishProvider.SetDefaultSlotID(llm.SlotBackground)
	reviewProvider := llm.NewTaskAdaptiveProvider(
		llmSettings.ReviewBaseURL,
		llmSettings.ReviewModel,
		llmSettings.ResolveAPIKeyForURL(llmSettings.ReviewBaseURL),
		igpuBaseURL,
		igpuModel,
	)
	reviewProvider.SetDefaultSlotID(llm.SlotBackground)

	reviewerAgent := agent.NewReviewerAgent(reviewProvider)
	// Agent Vérificateur indépendant : utilise 1min.AI / Cloud (ou iGPU en repli) pour valider les publications
	factCheckerAgent := agent.NewFactCheckerAgent(reviewProvider, webAgent)
	// Agent de Police Bibliographique : traque les chimères statistiques, co-auteurs fictifs et affiliations erronées
	biblioAuditorAgent := agent.NewBibliographicAuditorAgent(reviewProvider, webAgent)

	// Register scheduler handlers
	taskScheduler.RegisterHandler("play_music", scheduler.NewPlayMusicHandler(webAgent, taskScheduler))
	taskScheduler.RegisterHandler("agent_task", scheduler.NewAgentTaskHandler(igpuProvider, webAgent, eventHub, stm))
	taskScheduler.RegisterHandler("research_task", agent.NewResearchTaskHandler(webResearcher, eventHub, stm, ltm))
	taskScheduler.RegisterHandler("sysadmin", agent.NewSysadminTaskHandler(sysadminAgent, eventHub, stm))
	taskScheduler.RegisterHandler("publish_article", scheduler.NewPublishArticleHandlerWithBibliographicAuditor(eventHub, stm, publishProvider, webAgent, draftManager, reviewerAgent, factCheckerAgent, biblioAuditorAgent))
	taskScheduler.RegisterHandler("depublish_duplicates", scheduler.NewDepublishDuplicatesHandler(eventHub, stm, igpuProvider))
	taskScheduler.RegisterHandler("audit_and_fix_articles", scheduler.NewAuditAndFixArticlesHandlerWithBibliographicAuditor(eventHub, stm, publishProvider, draftManager, reviewerAgent, factCheckerAgent, biblioAuditorAgent))

	codeProvider := llm.NewTaskAdaptiveProvider(
		llmSettings.CodeBaseURL,
		llmSettings.CodeModel,
		llmSettings.ResolveAPIKeyForURL(llmSettings.CodeBaseURL),
		llmSettings.LocalBaseURL,
		llmSettings.LocalModel,
	)
	codeProvider.SetDefaultSlotID(llm.SlotBackground)

	skillManager := skills.NewSkillManager(codeProvider, "skills")
	webResearcher.SetSkillManager(skillManager)
	deltaTracker := deltatracker.NewTracker("delta_snapshots")
	errorLedger := memory.NewErrorLedger("pixel_error_ledger.json")
	factCheckerAgent.SetSkillManager(skillManager)
	factCheckerAgent.SetErrorLedger(errorLedger)
	taskScheduler.RegisterHandler("build_skill", skills.NewBuildSkillHandlerWithBroadcaster(skillManager, eventHub))

	taskScheduler.Start(ctx)

	// Lancement de la synchronisation initiale en arrière-plan des articles publiés
	go func() {
		ctxSync, cancelSync := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancelSync()
		fmt.Println("[Main] Synchronisation initiale des articles publiés sur AppliYou...")
		if _, err := scheduler.SyncPublishedArticles(ctxSync); err != nil {
			fmt.Printf("[Main] Avertissement : échec de la synchronisation initiale des articles : %v\n", err)
		} else {
			fmt.Println("[Main] Synchronisation initiale des articles publiée réussie.")
		}
	}()

	thoughtStream := memory.NewThoughtStream(50)
	unconscious := memory.NewUnconsciousManager()
	selfAwareness := agent.NewSelfAwarenessAgent(npuProvider, coreMem, ltm, thoughtStream, projectManager, unconscious, "pixel_self_knowledge.json")

	superior := agent.NewSuperiorAgent(provider, coreMem, ltm, webAgent, thoughtStream, unconscious, projectManager, taskScheduler, skillManager)
	superior.SetFastProvider(igpuProvider)
	superior.SetBackgroundProvider(npuProvider)
	superior.SetDraftManager(draftManager)
	superior.SetSelfAwareness(selfAwareness)
	superior.SetVoiceBridge(voiceBridge)
	superior.SetSleepManager(sleepManager)
	superior.SetDeviceBroadcaster(eventHub)
	superior.SetDeltaTracker(deltaTracker)
	superior.SetErrorLedger(errorLedger)

	sleepManager.SetSelfAwareness(selfAwareness)

	// 6. Init Curiosity Agent (iGPU) & Thalamic Gate (NPU)
	timeAgent := timeagent.NewTimeAgent()
	thalamicGate := agent.NewThalamicGate(npuProvider)
	curiosityAgent := agent.NewCuriosityAgent(igpuProvider, coreMem, stm, ltm, eventHub, timeAgent, webAgent, thoughtStream, sleepManager, taskScheduler, thalamicGate)
	curiosityAgent.SetSkillManager(skillManager)
	curiosityAgent.SetSelfAwareness(selfAwareness)
	curiosityAgent.SetVoiceBridge(voiceBridge)

	// 7. Init VisionAgent (dGPU multimodal) and start background sensory vision loop
	visionAgent := agent.NewVisionAgent(provider, coreMem, ltm, stm, thoughtStream, func(msg string) {
		eventHub.Broadcast(msg)
	})
	visionAgent.Start(ctx)
	superior.SetVisionAgent(visionAgent)
	curiosityAgent.SetVisionAgent(visionAgent)
	curiosityAgent.Start(ctx)

	// 7b. Init GmailAgent (NPU) and start background check loop
	gmailAgent := agent.NewGmailAgent(npuProvider, coreMem, stm, ltm, thoughtStream, eventHub)
	gmailAgent.Start(ctx)

	// 7c. Init ServerMonitorAgent (NPU) and start background hourly monitoring loop on appliyou.fr
	serverMonitorAgent := agent.NewServerMonitorAgent(npuProvider, coreMem, stm, ltm, thoughtStream, eventHub, skillManager)
	serverMonitorAgent.Start(ctx)

	// 7c-bis. Init CyberWatchAgent (0% GPU/NPU, pur I/O réseau non-bloquant) pour alertes CVE / CERT-FR / CISA KEV en temps réel
	cyberWatchAgent := agent.NewCyberWatchAgent(stm, thoughtStream, eventHub, skillManager, timeAgent)
	cyberWatchAgent.Start(ctx)

	// 7d. DJ Studio Focus Mode: immediately abort heavy background LLM / scheduler jobs when DJ Studio is active
	resourceagent.RegisterOnDJStudioEnter(func() {
		sleepManager.CancelBackgroundTasks()
		if cancelled := taskScheduler.CancelBackgroundTasksForDJMode(); cancelled > 0 {
			fmt.Printf("[DJMode] %d tâche(s) de fond du scheduler interrompue(s) pour libérer le CPU/GPU.\n", cancelled)
		}
	})

	speakerVerifier := voice.NewSpeakerVerifier("pixel_speaker_profile.json", "bin", "internal/voice/speaker_worker.py", "http://127.0.0.1:8090")
	go func() {
		if err := speakerVerifier.EnsureWorker(ctx); err != nil {
			fmt.Printf("[SpeakerVerifier] Worker ONNX inactif (mode dégradé sans signature vocale) : %v\n", err)
		} else {
			fmt.Println("[SpeakerVerifier] Micro-service ONNX de signature vocale prêt sur 127.0.0.1:8090.")
		}
	}()

	// 8. Démarrage de l'Interface Web locale
	// Synchroniser persistance + routage iGPU/tâches locales + alertes SSE à chaque bascule à chaud / rollback
	llmRouter.OnProfileChanged = func(newProfileID string, cfg llm.LLMProfileConfig, reason string) {
		coreMem.SetActiveLLMProfile(newProfileID, cfg.BaseURL, cfg.Model)
		updated := coreMem.GetLLMSettings()
		if newProfileID == llm.ProfileIDQwen4 && llmRouter.PauseVulkanOnQwen4 {
			igpuProvider.SetLocalRouter(llmRouter)
			npuProvider.SetLocalFallback(cfg.BaseURL, cfg.Model)
		} else {
			igpuProvider.SetLocalRouter(nil)
			igpuProvider.SetLocalFallback(cfg.BaseURL, cfg.Model)
			npuProvider.SetLocalFallback(igpuBaseURL, igpuModel)
		}
		if strings.Contains(updated.PublishBaseURL, "52625") || strings.Contains(updated.PublishBaseURL, "52627") {
			publishProvider.SetLocalRouter(llmRouter)
		}
		if strings.Contains(updated.ReviewBaseURL, "52625") || strings.Contains(updated.ReviewBaseURL, "52627") {
			reviewProvider.SetLocalRouter(llmRouter)
		}
		if strings.Contains(updated.CodeBaseURL, "52625") || strings.Contains(updated.CodeBaseURL, "52627") {
			codeProvider.SetLocalRouter(llmRouter)
		}
		if strings.HasPrefix(reason, "circuit_breaker") {
			eventHub.Broadcast(fmt.Sprintf("⚠️ [LLM Rollback] Basculement automatique vers %s (%s).", cfg.Label, reason))
		}
	}
	// Initial alignment of local dGPU task providers onto llmRouter so hot-swap/circuit-breaker applies uniformly
	if strings.Contains(llmSettings.PublishBaseURL, "52625") || strings.Contains(llmSettings.PublishBaseURL, "52627") {
		publishProvider.SetLocalRouter(llmRouter)
	}
	if strings.Contains(llmSettings.ReviewBaseURL, "52625") || strings.Contains(llmSettings.ReviewBaseURL, "52627") {
		reviewProvider.SetLocalRouter(llmRouter)
	}
	if strings.Contains(llmSettings.CodeBaseURL, "52625") || strings.Contains(llmSettings.CodeBaseURL, "52627") {
		codeProvider.SetLocalRouter(llmRouter)
	}

	fmt.Println("Le Cerveau de Pixel tourne. Lancement de l'interface graphique...")
	go func() {
		bootCtx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
		defer cancel()
		if err := llmRouter.EnsureActiveBackend(bootCtx); err != nil {
			fmt.Printf("[LLMRouter] Avertissement démarrage moteur actif : %v\n", err)
			return
		}
		// Préchauffage léger asynchrone (1 token sur slot 1) : recharge les pages mmap en RAM
		// après démarrage ou réveil système sans perturber le KV-cache chat du slot 0.
		warmCtx, warmCancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer warmCancel()
		warmCtx = llm.WithSlotID(llm.WithProfile(warmCtx, llm.ProfileRealtime), llm.SlotBackground)
		warmStart := time.Now()
		if _, err := llmRouter.GenerateDetailed(warmCtx, []llm.Message{{Role: llm.RoleUser, Content: "ping"}}, 1); err != nil {
			fmt.Printf("[LLMRouter] Avertissement préchauffage moteur actif : %v\n", err)
		} else {
			fmt.Printf("[LLMRouter] Préchauffage du moteur actif (%s) réussi en %v.\n", llmRouter.ActiveProfileID(), time.Since(warmStart).Round(time.Millisecond))
		}
	}()
	webServer := api.NewServer(superior, coreMem, stm, sleepManager, profiler, projectAgent, projectManager, eventHub, taskScheduler, adaptiveProvider)
	webServer.SetLLMRouter(llmRouter)
	webServer.SetTaskProviders(publishProvider, reviewProvider, igpuBaseURL, igpuModel)
	webServer.SetNPUProvider(npuProvider)
	webServer.SetVoiceBridge(voiceBridge)
	webServer.SetSpeakerVerifier(speakerVerifier)
	port := strings.TrimSpace(os.Getenv("PIXEL_PORT"))
	if port == "" {
		port = "8080"
	}
	log.Fatal(webServer.Start(port))
}
