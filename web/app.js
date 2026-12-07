/* ── Toast notifications système (hors flux chat) ─────────────────────── */
window.showToast = function(message, type = 'info') {
    const toast = document.createElement('div');
    const colors = {
        info:    'rgba(96,165,250,0.15)',
        warning: 'rgba(245,158,11,0.15)',
        error:   'rgba(239,68,68,0.15)',
    };
    const borders = {
        info:    'rgba(96,165,250,0.4)',
        warning: 'rgba(245,158,11,0.4)',
        error:   'rgba(239,68,68,0.4)',
    };
    toast.style.cssText = `
        position: fixed; bottom: 80px; left: 50%; transform: translateX(-50%) translateY(20px);
        background: ${colors[type] || colors.info};
        border: 1px solid ${borders[type] || borders.info};
        backdrop-filter: blur(12px); -webkit-backdrop-filter: blur(12px);
        color: rgba(255,255,255,0.85); padding: 8px 16px; border-radius: 20px;
        font-size: 0.82em; font-family: Inter, sans-serif; font-style: italic;
        max-width: 420px; text-align: center; z-index: 9999;
        opacity: 0; transition: opacity 0.3s ease, transform 0.3s ease;
        pointer-events: none; white-space: nowrap; overflow: hidden; text-overflow: ellipsis;
    `;
    toast.textContent = message;
    document.body.appendChild(toast);
    requestAnimationFrame(() => {
        toast.style.opacity = '1';
        toast.style.transform = 'translateX(-50%) translateY(0)';
    });
    setTimeout(() => {
        toast.style.opacity = '0';
        toast.style.transform = 'translateX(-50%) translateY(10px)';
        setTimeout(() => toast.remove(), 400);
    }, 4000);
};

document.addEventListener('DOMContentLoaded', () => {
    const chatBox = document.getElementById('chat-box');
    const chatForm = document.getElementById('chat-form');
    const userInput = document.getElementById('user-input');
    let currentUserName = "Marcelo";
    
    // Charger la Core Memory, les apprentissages, l'historique du chat et la santé matérielle
    fetchCoreMemory();
    fetchLTMLearnings();
    fetchChatHistory();
    fetchSystemStatus();
    fetchActiveProject();
    fetchTasks();
    fetchLLMSettings();
    fetchVisionSettings();

    // Rafraichir toutes les 10 secondes pour voir l'évolution
    setInterval(() => {
        fetchCoreMemory();
        fetchLTMLearnings();
        fetchSystemStatus();
        fetchActiveProject();
    }, 10000);

    // Rafraichir l'état du Scheduler de tâches toutes les 2 secondes (temps réel)
    setInterval(() => {
        fetchTasks();
    }, 2000);

    // Menu déroulant "Cerveau & Mémoire" et gestion des onglets
    const menuBtn = document.getElementById('memory-menu-btn');
    const dropdown = document.getElementById('memory-dropdown');
    
    if (menuBtn && dropdown) {
        menuBtn.addEventListener('click', (e) => {
            e.stopPropagation();
            const isShown = dropdown.classList.toggle('show');
            menuBtn.classList.toggle('active', isShown);
            menuBtn.setAttribute('aria-expanded', isShown ? 'true' : 'false');
        });

        // Fermer le menu lors d'un clic en dehors
        document.addEventListener('click', (e) => {
            if (!dropdown.contains(e.target) && !menuBtn.contains(e.target)) {
                dropdown.classList.remove('show');
                menuBtn.classList.remove('active');
                menuBtn.setAttribute('aria-expanded', 'false');
            }
        });
    }

    // Commutation des onglets
    const tabButtons = document.querySelectorAll('.tab-btn');
    tabButtons.forEach(btn => {
        btn.addEventListener('click', () => {
            const tabId = btn.getAttribute('data-tab');
            switchToTab(tabId);
        });
    });

    function switchToTab(tabId) {
        document.querySelectorAll('.tab-btn').forEach(b => {
            b.classList.toggle('active', b.getAttribute('data-tab') === tabId);
        });
        document.querySelectorAll('.tab-pane').forEach(p => {
            p.classList.toggle('active', p.id === tabId);
        });
    }

    // Écouter les événements proactifs du serveur (CuriosityAgent)
    const eventSource = new EventSource('/api/events');
    eventSource.onmessage = (event) => {
        try {
            const data = JSON.parse(event.data);
            if (data.proactive_message) {
                if (data.proactive_message.startsWith("VISION:")) {
                    const desc = data.proactive_message.substring(7);
                    const visionDescEl = document.getElementById('vision-desc');
                    if (visionDescEl) {
                        visionDescEl.textContent = desc;
                        // Sleek fade-in feedback
                        visionDescEl.style.opacity = '0';
                        setTimeout(() => {
                            visionDescEl.style.transition = 'opacity 0.5s ease';
                            visionDescEl.style.opacity = '1';
                        }, 50);
                    }
                    if (desc.toLowerCase().includes("caméra éteinte")) {
                        applyCameraUIState(false);
                    } else if (desc.toLowerCase().includes("caméra activée")) {
                        applyCameraUIState(true);
                    }
                } else if (data.proactive_message.startsWith("AUDIO_STREAM:")) {
                    // Événement interne pour le streaming audio vers l'application Android : ne pas afficher dans le chat web
                    return;
                } else if (data.proactive_message.includes("[Échange autonome avec Gemini]") || data.proactive_message.includes("[Échange avec Gemini]")) {
                    // Dialogue autonome interne : ne pas afficher dans le chat web ni synthétiser au TTS
                    return;
                } else {
                    const stripped = data.proactive_message.replace(/[\s\.\!\?,:;…]+/g, '').toLowerCase();
                    if (stripped === 'hm' || stripped === 'hmm' || stripped === 'hum' || stripped === 'euh' || stripped === '') {
                        return;
                    }
                    appendMessage(data.proactive_message, 'pixel');
                    if (window.voiceController) {
                        const summary = window.voiceController.summarizeTaskFailureForTts(data.proactive_message);
                        const ttsPayload = summary !== null ? summary : data.proactive_message;
                        window.voiceController.startSpeechSession();
                        window.voiceController.feedChunk(ttsPayload);
                        window.voiceController.finalizeSpeech();
                    }
                }
            }
        } catch (e) {
            console.error("Error parsing proactive event:", e);
        }
    };

    const sleepBtn = document.getElementById('force-sleep-btn');
    sleepBtn.addEventListener('click', async () => {
        sleepBtn.disabled = true;
        sleepBtn.innerHTML = "Consolidation en cours...";
        try {
            await fetch('/api/force_sleep', { method: 'POST' });
            await fetchCoreMemory();
        } catch (err) {
            console.error(err);
        }
        sleepBtn.disabled = false;
        sleepBtn.innerHTML = `<svg viewBox="0 0 24 24" width="16" height="16" fill="none" stroke="currentColor" stroke-width="2"><path d="M21 12.79A9 9 0 1 1 11.21 3 7 7 0 0 0 21 12.79z"></path></svg> Forcer Sommeil (Sauvegarder)`;
    });

    function formatResponse(text) {
        let responseText = text;
        let thoughtText = "";

        const thoughtMarkers = [
            "**Pensée interne de Pixel :**",
            "**Pensée interne de Pixel:**",
            "Pensée interne de Pixel :",
            "Pensée interne de Pixel:",
            "**Pensée interne :**",
            "**Pensée interne:**",
            "Pensée interne :",
            "Pensée interne:"
        ];

        let markerIndex = -1;
        let markerLength = 0;

        for (const marker of thoughtMarkers) {
            const idx = responseText.indexOf(marker);
            if (idx !== -1) {
                markerIndex = idx;
                markerLength = marker.length;
                break;
            }
        }

        if (markerIndex !== -1) {
            thoughtText = responseText.substring(markerIndex + markerLength).trim();
            responseText = responseText.substring(0, markerIndex).trim();

            // Clean up asterisks and underscores around the thought
            thoughtText = thoughtText.replace(/^[\s*_~]+|[\s*_~]+$/g, '');
        }

        const directMarkers = [
            "**Réponse directe :**",
            "**Réponse directe:**",
            "Réponse directe :",
            "Réponse directe:",
            "**Réponse :**",
            "**Réponse:**",
            "Réponse :",
            "Réponse:"
        ];

        for (const marker of directMarkers) {
            if (responseText.startsWith(marker)) {
                responseText = responseText.substring(marker.length).trim();
                break;
            }
        }
        
        responseText = responseText.replace(/^[\s*_~]+|[\s*_~]+$/g, '');

        function parseMarkdown(text) {
            if (!text) return "";
            
            // Headers
            text = text.replace(/^#### (.*$)/gim, '<h4 class="md-h4">$1</h4>');
            text = text.replace(/^### (.*$)/gim, '<h3 class="md-h3">$1</h3>');
            text = text.replace(/^## (.*$)/gim, '<h2 class="md-h2">$1</h2>');
            text = text.replace(/^# (.*$)/gim, '<h1 class="md-h1">$1</h1>');
            
            // Bold
            text = text.replace(/\*\*(.*?)\*\*/g, '<strong>$1</strong>');
            
            // Italic
            text = text.replace(/\*(.*?)\*/g, '<em>$1</em>');
            
            // Links
            text = text.replace(/\[([^\]]+)\]\(([^)]+)\)/g, '<a href="$2" target="_blank" class="md-link">$1</a>');
            
            // Lists
            text = text.replace(/^\s*-\s+(.*$)/gim, '<li class="md-li">$1</li>');
            
            // Replace \n with <br>
            text = text.replace(/\n/g, '<br>');
            
            // Clean up <br> before/after block elements to avoid huge gaps
            text = text.replace(/(<\/h[1-4]>|<li[^>]*>.*<\/li>)<br>/g, '$1');
            text = text.replace(/<br>(<h[1-4]>|<li[^>]*>)/g, '$1');
            
            return text;
        }

        let formattedResponseText = parseMarkdown(responseText);
        let formattedThoughtText = thoughtText ? parseMarkdown(thoughtText) : "";

        if (thoughtText) {
            return `
                <div class="direct-reply">${formattedResponseText}</div>
                <div class="thought-container">
                    <div class="thought-header">
                        <svg viewBox="0 0 24 24" width="12" height="12" fill="none" stroke="currentColor" stroke-width="2.5" style="display: inline-block; vertical-align: middle;">
                            <path d="M9.59 4.59A2 2 0 1 1 11 8H9m10.59 11.41A2 2 0 1 1 18 16h2m-6 3h-2M6 19H4m4-7H6m14 0h-2m-8-5h2m-4 10h2M12 3v2m0 14v2M3 12h2m14 0h2"/>
                        </svg>
                        <span style="vertical-align: middle;">Pensée interne de Pixel</span>
                    </div>
                    <div class="thought-content">${formattedThoughtText}</div>
                </div>
            `;
        }

        return formattedResponseText;
    }

    chatForm.addEventListener('submit', async (e) => {
        e.preventDefault();

        // Arrêter immédiatement toute lecture vocale ou écoute active lors d'un nouvel envoi
        if (window.voiceController) {
            window.voiceController.startSpeechSession();
        }

        const text = userInput.value.trim();
        if (!text) return;

        // Désactiver l'input et le bouton d'envoi pour éviter les double-envois
        userInput.disabled = true;
        const sendBtn = chatForm.querySelector('button[type="submit"]');
        if (sendBtn) sendBtn.disabled = true;

        // Ajouter message utilisateur
        appendMessage(text, 'user');
        userInput.value = '';
        // Réinitialiser la hauteur de la textarea
        userInput.style.height = 'auto';
        userInput.style.overflowY = 'hidden';

        // Ajouter l'indicateur de chargement
        const loadingId = appendLoading();

        const chatAbortController = new AbortController();
        if (window.voiceController) {
            window.voiceController.setActiveChatAbortController(chatAbortController);
        }

        try {
            const response = await fetch('/api/chat', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({ message: text, sender: currentUserName }),
                signal: chatAbortController.signal
            });

            removeLoading(loadingId);

            // Create a new empty message bubble for the stream
            const msgDiv = document.createElement('div');
            msgDiv.className = `message pixel-message`;
            const avatarDiv = document.createElement('div');
            avatarDiv.className = 'avatar';
            avatarDiv.textContent = 'P';
            const bubbleDiv = document.createElement('div');
            bubbleDiv.className = 'bubble';
            msgDiv.appendChild(avatarDiv);
            msgDiv.appendChild(bubbleDiv);
            chatBox.appendChild(msgDiv);

            const reader = response.body.getReader();
            const decoder = new TextDecoder();
            let buffer = "";
            let accumulatedText = "";

            // Session déjà démarrée avant l'appel fetch

            while (true) {
                const { done, value } = await reader.read();
                if (done) break;
                
                buffer += decoder.decode(value, { stream: true });
                const lines = buffer.split('\n');
                
                // Keep the last partial line in the buffer
                buffer = lines.pop();
                
                for (const line of lines) {
                    if (line.startsWith('data: ')) {
                        const dataStr = line.substring(6).trim();
                        if (!dataStr) continue;
                        try {
                            const data = JSON.parse(dataStr);
                            if (data.error) {
                                bubbleDiv.textContent += "\nErreur système: " + data.error;
                            } else if (data.bridge_alert || data.bridge) {
                                // Alerte sonore moderne et discrète (réponse en cours de construction)
                                if (window.voiceController) {
                                    window.voiceController.enqueueBridge(data.sound_url || '/api/sounds/bridge');
                                }
                            } else if (data.chunk) {
                                accumulatedText += data.chunk;
                                bubbleDiv.innerHTML = formatResponse(accumulatedText);
                                chatBox.scrollTop = chatBox.scrollHeight;

                                // Alimenter la synthèse vocale avec le nouveau chunk
                                if (window.voiceController) {
                                    window.voiceController.feedChunk(data.chunk);
                                }
                            }
                        } catch(e) {
                            // ignore parse errors for partial json if any
                        }
                    }
                }
            }
            
            // Process any remaining buffer
            if (buffer.startsWith('data: ')) {
                const dataStr = buffer.substring(6).trim();
                try {
                    const data = JSON.parse(dataStr);
                    if (data.chunk) {
                        accumulatedText += data.chunk;
                        bubbleDiv.innerHTML = formatResponse(accumulatedText);

                        // Alimenter la synthèse vocale finale
                        if (window.voiceController) {
                            window.voiceController.feedChunk(data.chunk);
                        }
                    }
                } catch(e) {}
            }

            // Finaliser la lecture vocale (prononcer le reliquat du buffer)
            if (window.voiceController) {
                window.voiceController.finalizeSpeech();
            }

            // Supprimer la bulle si la réponse est vide (lancement direct sans bavardage)
            if (!accumulatedText.trim() && !bubbleDiv.textContent.trim()) {
                msgDiv.remove();
            }

            fetchCoreMemory(); // Mettre à jour au cas où le Profiler a agi
            fetchActiveProject(); // Mettre à jour le projet actif si besoin

            // Réactiver les entrées
            userInput.disabled = false;
            if (sendBtn) sendBtn.disabled = false;
            userInput.focus();
        } catch (err) {
            console.error("Full Error:", err);
            removeLoading(loadingId);
            appendMessage("Impossible de joindre le cerveau local. Erreur: " + err.message, 'pixel');

            if (window.voiceController) {
                window.voiceController.stopSpeaking();
                if (window.voiceController.handsfreeEnabled) {
                    setTimeout(() => {
                        if (!window.voiceController.isListening && !window.voiceController.isSpeakingSession) {
                            window.voiceController.startListening(true);
                        }
                    }, 1000);
                }
            }

            // Réactiver les entrées
            userInput.disabled = false;
            if (sendBtn) sendBtn.disabled = false;
            userInput.focus();
        }
    });

    window.appendMessage = appendMessage;

    function appendMessage(text, sender) {
        const msgDiv = document.createElement('div');
        msgDiv.className = `message ${sender}-message`;
        
        const avatarDiv = document.createElement('div');
        avatarDiv.className = 'avatar';
        avatarDiv.textContent = sender === 'pixel' ? 'P' : 'U';

        const bubbleDiv = document.createElement('div');
        bubbleDiv.className = 'bubble';
        if (sender === 'pixel') {
            bubbleDiv.innerHTML = formatResponse(text);
        } else {
            bubbleDiv.textContent = text;
        }

        msgDiv.appendChild(avatarDiv);
        msgDiv.appendChild(bubbleDiv);
        chatBox.appendChild(msgDiv);
        chatBox.scrollTop = chatBox.scrollHeight;
    }

    function appendLoading() {
        const id = 'loading-' + Date.now();
        const msgDiv = document.createElement('div');
        msgDiv.className = 'message pixel-message';
        msgDiv.id = id;

        const avatarDiv = document.createElement('div');
        avatarDiv.className = 'avatar';
        avatarDiv.textContent = 'P';

        const bubbleDiv = document.createElement('div');
        bubbleDiv.className = 'bubble loading-dots';
        bubbleDiv.innerHTML = '<div class="dot"></div><div class="dot"></div><div class="dot"></div>';

        msgDiv.appendChild(avatarDiv);
        msgDiv.appendChild(bubbleDiv);
        chatBox.appendChild(msgDiv);
        chatBox.scrollTop = chatBox.scrollHeight;
        
        return id;
    }

    function removeLoading(id) {
        const el = document.getElementById(id);
        if (el) el.remove();
    }

    async function fetchCoreMemory() {
        try {
            const res = await fetch('/api/core_memory');
            const data = await res.json();
            document.getElementById('agent-persona').textContent = data.agent_persona;
            
            const profile = data.user_profile;
            currentUserName = profile.static.name || "Marcelo";
            let html = `<strong>Nom:</strong> ${currentUserName}<br>`;
            html += `<strong>Rôle:</strong> ${profile.static.role}`;
            if (profile.volatile && Object.keys(profile.volatile).length > 0) {
                html += `<br><br><strong>État Actuel:</strong><br>`;
                for (const [k, v] of Object.entries(profile.volatile)) {
                    if (k === "Dernière vision") {
                        const visionDescEl = document.getElementById('vision-desc');
                        if (visionDescEl) {
                            visionDescEl.textContent = v;
                        }
                        continue;
                    }
                    html += `<div style="display:flex; justify-content:space-between; align-items:center; margin-bottom:3px;">
                        <span>&bull; <em>${k}</em>: ${v}</span>
                        <button onclick="window.deleteVolatileKey('${k.replace(/'/g, "\\'")}')" style="background:none; border:none; color:#ef4444; cursor:pointer; font-size:14px; padding:0 4px; line-height:1;" title="Supprimer cet état">&times;</button>
                    </div>`;
                }
            }
            if (data.dynamic_goals && data.dynamic_goals.length > 0) {
                const activeGoals = data.dynamic_goals.filter(g => g.status === 'active');
                if (activeGoals.length > 0) {
                    html += `<br><br><strong>🎯 Objectifs cognitifs :</strong><br>`;
                    for (const goal of activeGoals) {
                        html += `<div style="display:flex; justify-content:space-between; align-items:flex-start; margin-bottom:6px; background:rgba(255,255,255,0.04); padding:4px 6px; border-radius:4px;">
                            <span style="font-size:12px;">&bull; ${goal.description} <em>(Prio: ${goal.priority.toFixed(1)})</em></span>
                            <div style="display:flex; gap:4px; margin-left:6px; flex-shrink:0;">
                                <button onclick="window.resolveGoal('${goal.id}', 'completed')" style="background:rgba(34,197,94,0.2); border:1px solid #22c55e; color:#22c55e; border-radius:3px; cursor:pointer; font-size:11px; padding:1px 5px;" title="Marquer comme terminé">✓</button>
                                <button onclick="window.deleteGoal('${goal.id}')" style="background:rgba(239,68,68,0.2); border:1px solid #ef4444; color:#ef4444; border-radius:3px; cursor:pointer; font-size:11px; padding:1px 5px;" title="Supprimer l'objectif">&times;</button>
                            </div>
                        </div>`;
                    }
                }
            }
            document.getElementById('user-profile').innerHTML = html;
        } catch (e) {
            console.error("Impossible de lire la Core Memory", e);
        }
    }

    window.deleteVolatileKey = async function(key) {
        try {
            await fetch(`/api/core_memory/volatile?key=${encodeURIComponent(key)}`, { method: 'DELETE' });
            fetchCoreMemory();
        } catch (e) {
            console.error("Erreur suppression clé volatile", e);
        }
    };

    window.resolveGoal = async function(id, status) {
        try {
            await fetch('/api/core_memory/goal', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({ id, status })
            });
            fetchCoreMemory();
        } catch (e) {
            console.error("Erreur résolution objectif", e);
        }
    };

    window.deleteGoal = async function(id) {
        try {
            await fetch(`/api/core_memory/goal?id=${encodeURIComponent(id)}`, { method: 'DELETE' });
            fetchCoreMemory();
        } catch (e) {
            console.error("Erreur suppression objectif", e);
        }
    };

    async function fetchLTMLearnings() {
        try {
            const res = await fetch('/api/ltm_learnings');
            const memories = await res.json();
            const container = document.getElementById('ltm-learnings');
            if (!memories || memories.length === 0) {
                container.innerHTML = `<span style="color: rgba(255,255,255,0.4);">Aucun apprentissage enregistré pour le moment.</span>`;
                return;
            }
            let html = "";
            memories.forEach(m => {
                const date = new Date(m.timestamp).toLocaleString('fr-FR', {
                    day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit'
                });
                
                // Color mapping for categories
                let badgeColor = "#7c3aed"; // violet for technical
                if (m.category === "Project") badgeColor = "#3b82f6"; // blue
                if (m.category === "Personal") badgeColor = "#ec4899"; // pink
                if (m.category === "Decision") badgeColor = "#ef4444"; // red
                
                html += `<div style="margin-bottom: 12px; border-bottom: 1px solid rgba(255,255,255,0.05); padding-bottom: 8px;">
                    <div style="display: flex; justify-content: space-between; align-items: center; margin-bottom: 4px;">
                        <span style="font-size: 0.8em; color: rgba(255,255,255,0.4);">${date}</span>
                        <span style="font-size: 0.75em; background: ${badgeColor}; color: white; padding: 1px 6px; border-radius: 4px; font-weight: 600;">${m.category}</span>
                    </div>
                    <strong style="color: #60a5fa; display: block; font-size: 0.9em; margin-bottom: 2px;">${m.title}</strong>
                    <span style="color: rgba(255,255,255,0.8);">${m.action_summary}</span>
                </div>`;
            });
            container.innerHTML = html;
        } catch (e) {
            console.error("Impossible de lire les apprentissages LTM", e);
        }
    }

    async function fetchChatHistory() {
        try {
            const res = await fetch('/api/history');
            const messages = await res.json();
            if (!messages || messages.length === 0) return;
            
            // Clear default introductory bubble if we have a real conversation going on
            chatBox.innerHTML = "";
            
            messages.forEach(msg => {
                if (msg.content && (msg.content.includes("[Échange autonome avec Gemini]") || msg.content.includes("[Échange avec Gemini]"))) {
                    return;
                }
                const sender = msg.role === 'assistant' ? 'pixel' : 'user';
                appendMessage(msg.content, sender);
            });
        } catch (e) {
            console.error("Impossible de charger l'historique des messages", e);
        }
    }

    async function fetchSystemStatus() {
        try {
            const res = await fetch('/api/system_status');
            const data = await res.json();
            
            // Render internet
            const internetEl = document.getElementById('sys-internet');
            if (data.internet_active) {
                internetEl.textContent = "Actif";
                internetEl.style.color = "#10b981"; // green
            } else {
                internetEl.textContent = "Coupé";
                internetEl.style.color = "#ef4444"; // red
            }
            
            // Render RAM
            document.getElementById('sys-ram').textContent = `${data.ram_used_percent.toFixed(1)} %`;
            
            // Render CPU load
            document.getElementById('sys-cpu').textContent = `${data.load_average_1.toFixed(2)} / ${data.num_cpus}`;
            
            // Pulse color indicator
            const pulseEl = document.getElementById('health-pulse');
            pulseEl.className = ""; // clear classes
            
            const blockEl = document.getElementById('nervous-block');
            
            if (data.health_status === "Excellent") {
                pulseEl.classList.add('health-pulse-excellent');
                blockEl.style.borderLeftColor = "#10b981"; // green
            } else if (data.health_status === "Warning") {
                pulseEl.classList.add('health-pulse-warning');
                blockEl.style.borderLeftColor = "#f59e0b"; // yellow
            } else {
                pulseEl.classList.add('health-pulse-critical');
                blockEl.style.borderLeftColor = "#ef4444"; // red
            }
            
            // Render logs and auto-scroll
            const logsPre = document.getElementById('sys-logs');
            if (logsPre) {
                logsPre.textContent = data.logs;
                logsPre.scrollTop = logsPre.scrollHeight;
            }
            
        } catch (e) {
            console.error("Impossible de lire le statut système", e);
        }
    }

    async function fetchActiveProject() {
        try {
            const res = await fetch('/api/project');
            const projectTabBtn = document.getElementById('project-tab-btn');
            if (res.status === 404) {
                if (projectTabBtn) projectTabBtn.style.display = 'none';
                if (projectTabBtn && projectTabBtn.classList.contains('active')) {
                    switchToTab('tab-persona');
                }
                return;
            }
            const proj = await res.json();
            if (!proj || proj.status !== 'active') {
                if (projectTabBtn) projectTabBtn.style.display = 'none';
                if (projectTabBtn && projectTabBtn.classList.contains('active')) {
                    switchToTab('tab-persona');
                }
                return;
            }
            
            if (projectTabBtn) projectTabBtn.style.display = 'block';
            document.getElementById('project-title').textContent = proj.title;
            document.getElementById('project-central-idea').textContent = proj.central_idea;
            document.getElementById('project-goal').textContent = proj.goal;
            
            let currentStepDesc = "--";
            let stepsHtml = "";
            
            proj.steps.forEach(s => {
                let statusSymbol = "⬜";
                let style = "color: rgba(255,255,255,0.6);";
                if (s.status === "completed") {
                    statusSymbol = "✅";
                    style = "text-decoration: line-through; color: rgba(255,255,255,0.4);";
                } else if (s.id === proj.current_step_id || s.status === "active") {
                    statusSymbol = "🎯";
                    style = "color: #f59e0b; font-weight: 600;";
                    currentStepDesc = s.description;
                }
                stepsHtml += `<div style="display: flex; gap: 6px; margin-bottom: 4px; ${style}">
                    <span>${statusSymbol}</span>
                    <span>${s.description}</span>
                </div>`;
            });
            
            document.getElementById('project-current-step').textContent = currentStepDesc;
            document.getElementById('project-steps-list').innerHTML = stepsHtml;
            
        } catch (e) {
            console.error("Impossible de lire le projet actif", e);
            const projectTabBtn = document.getElementById('project-tab-btn');
            if (projectTabBtn) projectTabBtn.style.display = 'none';
        }
    }

    async function fetchTasks() {
        try {
            const res = await fetch('/api/tasks');
            const tasks = await res.json();
            
            const activeContainer = document.getElementById('active-task-content');
            const pendingList = document.getElementById('pending-tasks-list');
            const completedList = document.getElementById('completed-tasks-list');

            let activeHtml = `<span style="color: rgba(255,255,255,0.4);">Aucune tâche en cours d'exécution.</span>`;
            let pendingHtml = `<span style="color: rgba(255,255,255,0.4); font-size: 0.9em;">File d'attente vide.</span>`;
            let completedHtml = `<span style="color: rgba(255,255,255,0.4); font-size: 0.9em;">Aucun historique disponible.</span>`;

            let hasActive = false;
            let pendingTasks = [];
            let completedTasks = [];

            tasks.forEach(t => {
                if (t.status === 'running') {
                    hasActive = true;
                    // Format running task
                    activeHtml = `
                        <div style="display: flex; justify-content: space-between; align-items: flex-start; margin-bottom: 6px;">
                            <div>
                                <strong style="color: #60a5fa; font-size: 1.05em; display: block;">${t.name}</strong>
                                <span style="font-size: 0.8em; color: rgba(255,255,255,0.5);">ID: ${t.id.substring(0, 8)}...</span>
                            </div>
                            <button onclick="cancelTask('${t.id}')" style="background: rgba(239, 68, 68, 0.2); border: 1px solid rgba(239, 68, 68, 0.4); color: #fca5a5; padding: 2px 8px; border-radius: 4px; font-size: 0.8em; cursor: pointer; transition: background 0.3s;" onmouseover="this.style.background='rgba(239, 68, 68, 0.3)'" onmouseout="this.style.background='rgba(239, 68, 68, 0.2)'">Passer / Stop</button>
                        </div>
                        <div style="font-family: monospace; font-size: 0.78em; background: rgba(0,0,0,0.3); padding: 6px; border-radius: 4px; border: 1px solid rgba(255,255,255,0.05); max-height: 80px; overflow-y: auto; white-space: pre-wrap; color: #a7f3d0; margin-top: 4px;">${t.log || 'Démarrage...'}</div>
                    `;
                } else if (t.status === 'pending') {
                    pendingTasks.push(t);
                } else {
                    completedTasks.push(t);
                }
            });

            if (pendingTasks.length > 0) {
                pendingHtml = "";
                pendingTasks.forEach(t => {
                    const schedTime = new Date(t.scheduled_at).toLocaleTimeString('fr-FR', { hour: '2-digit', minute: '2-digit', second: '2-digit' });
                    pendingHtml += `
                        <div style="display: flex; justify-content: space-between; align-items: center; background: rgba(255,255,255,0.02); padding: 6px 8px; border-radius: 6px; border: 1px solid rgba(255,255,255,0.03);">
                            <div>
                                <strong style="color: #f59e0b; font-size: 0.9em; display: block;">${t.name}</strong>
                                <span style="font-size: 0.75em; color: rgba(255,255,255,0.4);">Planifié pour ${schedTime}</span>
                            </div>
                            <button onclick="cancelTask('${t.id}')" style="background: rgba(239, 68, 68, 0.15); border: 1px solid rgba(239, 68, 68, 0.3); color: #fca5a5; padding: 2px 6px; border-radius: 4px; font-size: 0.75em; cursor: pointer; transition: background 0.3s;" onmouseover="this.style.background='rgba(239, 68, 68, 0.25)'" onmouseout="this.style.background='rgba(239, 68, 68, 0.15)'">Retirer</button>
                        </div>
                    `;
                });
            }

            if (completedTasks.length > 0) {
                completedHtml = "";
                // Show last 5 completed tasks
                completedTasks.slice(-5).reverse().forEach(t => {
                    const timeStr = t.finished_at ? new Date(t.finished_at).toLocaleTimeString('fr-FR', { hour: '2-digit', minute: '2-digit' }) : '--:--';
                    let statusColor = "#10b981"; // completed (green)
                    let statusLabel = "Fini";
                    if (t.status === 'failed') {
                        statusColor = "#ef4444"; // failed (red)
                        statusLabel = "Échoué";
                    } else if (t.status === 'cancelled') {
                        statusColor = "#6b7280"; // cancelled (grey)
                        statusLabel = "Annulé";
                    }

                    completedHtml += `
                        <div style="background: rgba(255,255,255,0.01); padding: 6px 8px; border-radius: 6px; border: 1px solid rgba(255,255,255,0.02); display: flex; justify-content: space-between; align-items: center; font-size: 0.85em;">
                            <div>
                                <span style="font-weight: 600; color: rgba(255,255,255,0.85);">${t.name}</span>
                                ${t.error ? `<span style="color: #fca5a5; display: block; font-size: 0.8em;">Err: ${t.error}</span>` : ''}
                            </div>
                            <div style="text-align: right;">
                                <span style="font-size: 0.75em; background: ${statusColor}33; border: 1px solid ${statusColor}55; color: ${statusColor}; padding: 1px 5px; border-radius: 4px; font-weight: 600;">${statusLabel}</span>
                                <span style="display: block; font-size: 0.7em; color: rgba(255,255,255,0.3); margin-top: 2px;">${timeStr}</span>
                            </div>
                        </div>
                    `;
                });
            }

            activeContainer.innerHTML = activeHtml;
            pendingList.innerHTML = pendingHtml;
            completedList.innerHTML = completedHtml;

        } catch (e) {
            console.error("Impossible de lire les tâches du scheduler", e);
        }
    }

    // Attach cancelTask to window so it can be called from inline onclick attributes
    window.cancelTask = async function(id) {
        try {
            await fetch('/api/tasks/cancel', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({ id: id })
            });
            fetchTasks();
        } catch (err) {
            console.error("Erreur d'annulation de tâche:", err);
        }
    };

    // Attach clear history button event listener
    const clearBtn = document.getElementById('clear-tasks-btn');
    if (clearBtn) {
        clearBtn.addEventListener('click', async () => {
            try {
                await fetch('/api/tasks/clear', { method: 'POST' });
                fetchTasks();
            } catch (err) {
                console.error("Erreur lors du nettoyage de l'historique:", err);
            }
        });
    }

    // Initialiser le contrôleur vocal premium (STT & TTS)
    window.voiceController = new VoiceController();

	// Interrompre la lecture vocale si l'utilisateur commence à écrire un message manuellement
    if (userInput) {
        userInput.addEventListener('input', () => {
            if (userInput.value.trim() !== "" && window.voiceController) {
                window.voiceController.stopSpeaking();
                if (window.voiceController.handsfreeEnabled) {
                    window.voiceController.setHandsfree(false);
                    window.showToast("Passage en mode clavier seul", "info");
                }
            }
            // Auto-resize de la textarea
            userInput.style.overflowY = 'hidden';
            userInput.style.height = 'auto';
            userInput.style.height = Math.min(userInput.scrollHeight, 180) + 'px';
            if (userInput.scrollHeight > 180) userInput.style.overflowY = 'auto';
        });

        // Ctrl+Entrée → saut de ligne | Entrée seul → envoyer le message
        userInput.addEventListener('keydown', (e) => {
            if (e.key === 'Enter') {
                if (e.ctrlKey) {
                    // Insérer un saut de ligne à la position du curseur
                    e.preventDefault();
                    const start = userInput.selectionStart;
                    const end = userInput.selectionEnd;
                    userInput.value = userInput.value.substring(0, start) + '\n' + userInput.value.substring(end);
                    userInput.selectionStart = userInput.selectionEnd = start + 1;
                    // Déclencher l'auto-resize
                    userInput.dispatchEvent(new Event('input'));
                } else {
                    // Entrée seul : soumettre le formulaire
                    e.preventDefault();
                    const submitBtn = chatForm.querySelector('button[type="submit"]');
                    if (submitBtn) submitBtn.click();
                    else chatForm.dispatchEvent(new Event('submit', { cancelable: true }));
                }
            }
        });
    }

    // ═══════════════════════════════════════════════════════
    //  pixelLLM — Contrôleur de configuration LLM intelligent
    // ═══════════════════════════════════════════════════════
    window.pixelLLM = {
        // Définition des fournisseurs avec leurs métadonnées
        providers: {
            'local-pixel':  { url: 'http://127.0.0.1:52625/v1',                              isCloud: false, label: 'Pixel dGPU' },
            'local-qwen4':  { url: 'http://127.0.0.1:52627/v1',                              isCloud: false, label: 'Pixel Qwen4-35B-A3B' },
            'local-igpu':   { url: 'http://127.0.0.1:18081/v1',                              isCloud: false, label: 'Pixel iGPU' },
            'local-ollama': { url: 'http://127.0.0.1:11434/v1',                              isCloud: false, label: 'Ollama' },
            'local-lm':     { url: 'http://127.0.0.1:1234/v1',                               isCloud: false, label: 'LM Studio' },
            'onemin':       { url: 'https://api.1min.ai/openai/v1',                          isCloud: true,  label: '1min.AI',
                              models: [
                                  'gpt-4.1-mini', 'gpt-4.1', 'gpt-4o', 'gpt-4o-mini',
                                  'gpt-5', 'gpt-5-mini', 'gpt-5-nano', 'gpt-5.1', 'gpt-5.2', 'gpt-5.4', 'gpt-5.4-mini', 'gpt-5.5',
                                  'gpt-6-sol', 'gpt-6-luna', 'gpt-6-astra', 'o3',
                                  'deepseek-flash', 'deepseek-v4-pro',
                                  'qwen3.7-max', 'qwen3.7-plus', 'qwen3.7-flash', 'qwen3.6-plus', 'qwen3.6-flash', 'qwen-max', 'qwen-plus',
                                  'mistral-large-latest', 'mistral-medium-3-5', 'mistral-small-latest', 'magistral-medium-latest',
                                  'moonshotai/kimi-k2.7-code', 'moonshotai/kimi-k2.6',
                                  'glm-5.3', 'glm-5.2', 'meta/muse-spark-1.3'
                              ] },
            'gemini':       { url: 'https://generativelanguage.googleapis.com/v1beta/openai', isCloud: true,  label: 'Google Gemini',
                              models: ['gemini-3.5-flash', 'gemini-3.5-flash-lite', 'gemini-2.5-pro', 'gemini-2.5-flash', 'gemini-2.0-flash'] },
            'openai':       { url: 'https://api.openai.com/v1',                               isCloud: true,  label: 'OpenAI',
                              models: ['gpt-4.1', 'gpt-4.1-mini', 'gpt-4o', 'gpt-4o-mini'] },
            'groq':         { url: 'https://api.groq.com/openai/v1',                          isCloud: true,  label: 'Groq',
                              models: ['llama-3.3-70b-versatile', 'llama-3.1-8b-instant', 'mixtral-8x7b-32768'] },
            'anthropic':    { url: 'https://api.anthropic.com/v1',                            isCloud: true,  label: 'Anthropic',
                              models: ['claude-3-7-sonnet-20250219', 'claude-3-5-sonnet-20241022', 'claude-3-5-haiku-20241022'] },
        },

        // Cache des modèles locaux et 1min.AI chargés depuis le serveur
        _localModels: null,
        _oneMinModels: null,

        // Charge la liste des modèles locaux depuis /api/local-models pour un fournisseur précis
        async loadLocalModels(providerId = 'local-pixel') {
            this._localModelsByProv = this._localModelsByProv || {};
            if (this._localModelsByProv[providerId]) return this._localModelsByProv[providerId];
            try {
                const res = await fetch(`/api/local-models?provider=${encodeURIComponent(providerId)}`);
                const data = await res.json();
                this._localModelsByProv[providerId] = data.models || [];
            } catch(e) {
                this._localModelsByProv[providerId] = [];
            }
            return this._localModelsByProv[providerId];
        },

        // Charge la liste des modèles 1min.AI depuis /api/cloud-models?provider=onemin
        async loadOneMinModels(forceRefresh = false) {
            if (this._oneMinModels && !forceRefresh) return this._oneMinModels;
            try {
                const apiKey = document.getElementById('llm-onemin-key')?.value || '';
                const url = '/api/cloud-models?provider=onemin' + (apiKey ? `&api_key=${encodeURIComponent(apiKey)}` : '');
                const res = await fetch(url);
                const data = await res.json();
                if (data.models && data.models.length > 0) {
                    this._oneMinModels = data.models;
                    this.providers['onemin'].models = data.models;
                    return this._oneMinModels;
                }
            } catch(e) {
                console.warn("Impossible de charger la liste distante 1min.AI, utilisation de la liste de référence", e);
            }
            return this.providers['onemin'].models;
        },

        // Rafraîchit manuellement la liste des modèles 1min.AI dans tous les menus déroulants
        async refreshOneMinModels() {
            const models = await this.loadOneMinModels(true);
            const defaults = { publish: 'gpt-4.1', review: 'mistral-large-latest', code: 'qwen3.7-max' };
            for (const sec of ['publish', 'review', 'code']) {
                const provSel = document.getElementById(`${sec}-provider`);
                if (provSel && provSel.value !== 'onemin') {
                    provSel.value = 'onemin';
                    await this.onProviderChange(sec, 'onemin');
                }
            }
            for (const sec of ['main', 'publish', 'review', 'code']) {
                const provSel = document.getElementById(`${sec}-provider`);
                if (provSel && provSel.value === 'onemin') {
                    const modSel = document.getElementById(`${sec}-model-select`);
                    const current = (modSel && models.includes(modSel.value)) ? modSel.value : (defaults[sec] || 'gpt-4.1-mini');
                    await this.populateModelSelect(`${sec}-model-select`, 'onemin', current);
                }
            }
            if (window.showToast) {
                window.showToast(`✅ ${models.length} modèles 1min.AI chargés dans les menus !`, "info");
            }
        },

        // Peuple un <select> de modèles
        async populateModelSelect(selectId, providerId, currentModel) {
            const sel = document.getElementById(selectId);
            if (!sel) return;
            sel.innerHTML = '<option value="">— chargement… —</option>';

            const prov = this.providers[providerId] || this.providers['local-pixel'];
            let models = [];

            if (providerId === 'onemin') {
                models = await this.loadOneMinModels();
            } else if (prov.isCloud) {
                models = prov.models || [];
            } else if (providerId === 'local-qwen4') {
                const loc = await this.loadLocalModels('local-qwen4');
                models = Array.from(new Set(['qwen4-35b-a3b', ...loc.filter(m => m && !m.startsWith('d3:') && !m.startsWith('qwen3'))]));
            } else if (providerId === 'local-igpu' || providerId === 'local-pixel') {
                const loc = await this.loadLocalModels(providerId);
                models = Array.from(new Set(['qwen3.5:9b', ...loc.filter(m => m && !m.startsWith('d3:') && !m.toLowerCase().includes('qwen4'))]));
            } else {
                models = await this.loadLocalModels(providerId);
            }

            // Éviter d'injecter un modèle incohérent (ex. d3:edge ou qwen3.5:9b sur Qwen4)
            const isMismatchedLocal =
                (providerId === 'local-qwen4' && currentModel && (currentModel.startsWith('d3:') || currentModel.toLowerCase().startsWith('qwen3'))) ||
                ((providerId === 'local-pixel' || providerId === 'local-igpu') && currentModel && (currentModel.startsWith('d3:') || currentModel.toLowerCase().includes('qwen4')));
            if (currentModel && !isMismatchedLocal && !models.includes(currentModel)) {
                models = [currentModel, ...models];
            }
            const effectiveModel = isMismatchedLocal ? (models[0] || '') : currentModel;

            sel.innerHTML = '';
            if (models.length === 0) {
                sel.innerHTML = '<option value="">— aucun modèle trouvé —</option>';
                return;
            }
            models.forEach(m => {
                const opt = document.createElement('option');
                opt.value = m;
                opt.textContent = m;
                if (m === effectiveModel) opt.selected = true;
                sel.appendChild(opt);
            });
            if (!sel.value && models.length > 0) sel.value = models[0];
        },

        _sectionElements(section) {
            const map = {
                main:    { urlDisp: 'main-url-display',    urlHid: 'llm-local-url',   modSel: 'main-model-select',    modHid: 'llm-local-model' },
                publish: { urlDisp: 'publish-url-display', urlHid: 'llm-publish-url', modSel: 'publish-model-select', modHid: 'llm-publish-model' },
                review:  { urlDisp: 'review-url-display',  urlHid: 'llm-review-url',  modSel: 'review-model-select',  modHid: 'llm-review-model' },
                code:    { urlDisp: 'code-url-display',    urlHid: 'llm-code-url',    modSel: 'code-model-select',    modHid: 'llm-code-model' },
            };
            return map[section] || map.main;
        },

        // Appelé quand l'utilisateur change de fournisseur
        async onProviderChange(section, providerId) {
            const prov = this.providers[providerId];
            if (!prov) return;

            const ids = this._sectionElements(section);

            const urlDisplay = document.getElementById(ids.urlDisp);
            const urlHidden  = document.getElementById(ids.urlHid);
            if (urlDisplay) urlDisplay.textContent = prov.url;
            if (urlHidden)  urlHidden.value = prov.url;

            if (section === 'main') {
                const cloudUrlHidden = document.getElementById('llm-cloud-url');
                if (cloudUrlHidden) cloudUrlHidden.value = prov.isCloud ? prov.url : 'https://api.1min.ai/openai/v1';
                const modeHidden = document.getElementById('llm-mode-select');
                if (modeHidden) modeHidden.value = prov.isCloud ? 'cloud' : 'local';
            }

            const currentModel = document.getElementById(ids.modHid)?.value || '';
            await this.populateModelSelect(ids.modSel, providerId, currentModel);

            const modelSel = document.getElementById(ids.modSel);
            if (modelSel) {
                const hidEl = document.getElementById(ids.modHid);
                if (hidEl) hidEl.value = modelSel.value;
                if (section === 'main') {
                    const cmEl = document.getElementById('llm-cloud-model');
                    if (cmEl) cmEl.value = modelSel.value;
                }
            }

            this.updateApiKeyVisibility();
        },

        // Affiche la clé API Cloud secondaire uniquement si un provider cloud non-1min est sélectionné
        updateApiKeyVisibility() {
            const sections = ['main', 'publish', 'review', 'code'];
            let isOtherCloud = false;
            for (const s of sections) {
                const p = document.getElementById(`${s}-provider`)?.value || '';
                if (this.providers[p]?.isCloud && p !== 'onemin') {
                    isOtherCloud = true;
                }
            }
            const section = document.getElementById('api-key-section');
            if (section) section.style.display = isOtherCloud ? 'block' : 'none';
        },

        // Détecte le provider à partir d'une URL
        providerFromUrl(url) {
            if (!url) return 'local-pixel';
            if (url.includes('1min.ai')) return 'onemin';
            if (url.includes('generativelanguage.googleapis.com')) return 'gemini';
            if (url.includes('api.openai.com')) return 'openai';
            if (url.includes('api.groq.com')) return 'groq';
            if (url.includes('api.anthropic.com')) return 'anthropic';
            if (url.includes('52627')) return 'local-qwen4';
            if (url.includes('18081')) return 'local-igpu';
            if (url.includes('11434')) return 'local-ollama';
            if (url.includes('1234')) return 'local-lm';
            return 'local-pixel';
        },

        // Initialise l'interface à partir des settings sauvegardés
        async init(settings) {
            const oneminKeyInput = document.getElementById('llm-onemin-key');
            if (oneminKeyInput) oneminKeyInput.value = settings.onemin_api_key || '';

            const keyInput = document.getElementById('llm-cloud-key');
            if (keyInput) keyInput.value = settings.cloud_api_key || '';

            const publishUrl = settings.publish_base_url || 'https://api.1min.ai/openai/v1';
            const publishMod = settings.publish_model || 'gpt-4.1-mini';
            const reviewUrl  = settings.review_base_url  || 'https://api.1min.ai/openai/v1';
            const reviewMod  = settings.review_model  || 'gpt-4.1-mini';
            const codeUrl    = settings.code_base_url    || 'http://127.0.0.1:52625/v1';
            const codeMod    = settings.code_model    || '';

            // Restaurer les champs cachés
            const setVal = (id, val) => { const el = document.getElementById(id); if (el) el.value = val; };
            setVal('llm-local-url',     settings.local_base_url || 'http://127.0.0.1:52625/v1');
            setVal('llm-cloud-url',     settings.cloud_base_url || 'https://api.1min.ai/openai/v1');
            setVal('llm-local-model',   settings.local_model || '');
            setVal('llm-cloud-model',   settings.cloud_model || '');
            setVal('llm-publish-url',   publishUrl);
            setVal('llm-publish-model', publishMod);
            setVal('llm-review-url',    reviewUrl);
            setVal('llm-review-model',  reviewMod);
            setVal('llm-code-url',      codeUrl);
            setVal('llm-code-model',    codeMod);

            // Déduire le bon provider pour chaque section
            const mainUrl = settings.active_mode === 'cloud' ? settings.cloud_base_url : settings.local_base_url;
            const mainProviderId    = this.providerFromUrl(mainUrl);
            const publishProviderId = this.providerFromUrl(publishUrl);
            const reviewProviderId  = this.providerFromUrl(reviewUrl);
            const codeProviderId    = this.providerFromUrl(codeUrl);

            setVal('main-provider',    mainProviderId);
            setVal('publish-provider', publishProviderId);
            setVal('review-provider',  reviewProviderId);
            setVal('code-provider',    codeProviderId);

            const setTxt = (id, val) => { const el = document.getElementById(id); if (el) el.textContent = val; };
            setTxt('main-url-display',    this.providers[mainProviderId]?.url    || mainUrl);
            setTxt('publish-url-display', this.providers[publishProviderId]?.url || publishUrl);
            setTxt('review-url-display',  this.providers[reviewProviderId]?.url  || reviewUrl);
            setTxt('code-url-display',    this.providers[codeProviderId]?.url    || codeUrl);

            // Charger les listes de modèles pour les 4 cerveaux
            const mainCurrentModel = settings.active_mode === 'cloud' ? settings.cloud_model : settings.local_model;
            await this.populateModelSelect('main-model-select',    mainProviderId,    mainCurrentModel);
            await this.populateModelSelect('publish-model-select', publishProviderId, publishMod);
            await this.populateModelSelect('review-model-select',  reviewProviderId,  reviewMod);
            await this.populateModelSelect('code-model-select',    codeProviderId,    codeMod);

            this.updateApiKeyVisibility();

            // Mettre à jour l'indicateur de connexion
            const connectionEl = document.querySelector('.header-info p');
            if (connectionEl) {
                const modelName = settings.active_mode === 'cloud' ? (settings.cloud_model || '1min.AI') : (settings.local_model || 'Local');
                const modeLabel = { local: 'Local', cloud: 'Cloud', auto: 'Hybride', adaptive: 'Hybride' }[settings.active_mode] || 'Local';
                connectionEl.textContent = `Connexion neurale établie via ${modelName} (${modeLabel})`;
            }
        }
    };

    // ═══════════════════════════════════════════════════════
    //  pixelLLMRouter — Hot-Swap & Rollback Qwen4 <-> Qwen3.5
    // ═══════════════════════════════════════════════════════
    window.pixelLLMRouter = {
        state: null,
        busy: false,

        _pillHTML(status) {
            if (status === 'online') return '<span style="color:#34d399; font-weight:600;">● En ligne</span>';
            if (status === 'loading') return '<span style="color:#fbbf24; font-weight:600;">● Chargement…</span>';
            return '<span style="color:#94a3b8;">○ Hors ligne (mémoire libre)</span>';
        },

        _showFeedback(text, isError = false) {
            const box = document.getElementById('llm-action-feedback');
            if (!box) return;
            box.style.display = 'block';
            box.style.borderColor = isError ? 'rgba(239,68,68,0.45)' : 'rgba(52,211,153,0.40)';
            box.style.color = isError ? '#fca5a5' : '#e2e8f0';
            box.textContent = text;
        },

        render(status) {
            if (!status) return;
            this.state = status;
            const active = status.active_profile || 'qwen35-9b';
            const isQwen4 = active === 'qwen4-35b-a3b';

            const badge = document.getElementById('llm-active-badge');
            if (badge) {
                badge.textContent = isQwen4 ? 'ACTIF : Qwen4-35B-A3B' : 'ACTIF : Qwen3.5-9B';
                badge.style.background = isQwen4 ? 'rgba(16,185,129,0.22)' : 'rgba(59,130,246,0.22)';
                badge.style.borderColor = isQwen4 ? 'rgba(16,185,129,0.55)' : 'rgba(96,165,250,0.55)';
                badge.style.color = isQwen4 ? '#6ee7b7' : '#93c5fd';
            }

            const p4 = status.profiles?.['qwen4-35b-a3b'];
            const p35 = status.profiles?.['qwen35-9b'];

            const pill4 = document.getElementById('llm-pill-qwen4');
            if (pill4 && p4) pill4.innerHTML = this._pillHTML(p4.status);
            const meta4 = document.getElementById('llm-meta-qwen4');
            if (meta4 && p4) {
                const lat = p4.avg_latency_ms > 0 ? ` • ${Math.round(p4.avg_latency_ms)} ms` : '';
                const tps = p4.last_tokens_per_sec > 0 ? ` • ${p4.last_tokens_per_sec.toFixed(1)} tok/s` : '';
                meta4.textContent = `Hybride RTX 5060 + 32Go RAM${lat}${tps}`;
            }

            const pill35 = document.getElementById('llm-pill-qwen35');
            if (pill35 && p35) pill35.innerHTML = this._pillHTML(p35.status);
            const meta35 = document.getElementById('llm-meta-qwen35');
            if (meta35 && p35) {
                const lat = p35.avg_latency_ms > 0 ? ` • ${Math.round(p35.avg_latency_ms)} ms` : '';
                const tps = p35.last_tokens_per_sec > 0 ? ` • ${p35.last_tokens_per_sec.toFixed(1)} tok/s` : '';
                meta35.textContent = `Secours / Stable (CUDA)${lat}${tps}`;
            }

            const card4 = document.getElementById('llm-card-qwen4');
            const card35 = document.getElementById('llm-card-qwen35');
            if (card4) card4.style.borderColor = isQwen4 ? 'rgba(52,211,153,0.65)' : 'rgba(255,255,255,0.08)';
            if (card35) card35.style.borderColor = !isQwen4 ? 'rgba(96,165,250,0.65)' : 'rgba(255,255,255,0.08)';

            const mem = status.memory || {};
            const vramEl = document.getElementById('llm-vram-text');
            if (vramEl) {
                if (mem.vram_total_mb > 0) {
                    vramEl.textContent = `VRAM : ${(mem.vram_used_mb / 1024).toFixed(2)} / ${(mem.vram_total_mb / 1024).toFixed(2)} Go (${Math.round(mem.vram_percent)}%)`;
                } else {
                    vramEl.textContent = 'VRAM : n/d';
                }
            }
            const ramEl = document.getElementById('llm-ram-text');
            if (ramEl && mem.ram_total_mb > 0) {
                ramEl.textContent = `RAM : ${(mem.ram_used_mb / 1024).toFixed(1)} / ${(mem.ram_total_mb / 1024).toFixed(1)} Go (${Math.round(mem.ram_percent)}%)`;
            }
            const cbEl = document.getElementById('llm-cb-text');
            if (cbEl) {
                cbEl.textContent = `Circuit-Breaker : ${status.consecutive_failures || 0}/${status.failure_threshold || 3}`;
                cbEl.style.color = (status.consecutive_failures || 0) > 0 ? '#fbbf24' : '#94a3b8';
            }

            const switchBtn = document.getElementById('llm-switch-btn');
            if (switchBtn && !this.busy) {
                switchBtn.disabled = !!status.switching;
                if (isQwen4) {
                    switchBtn.textContent = '⏪ Revenir sur Qwen3.5-9B (Rollback)';
                    switchBtn.style.background = 'linear-gradient(90deg, #d97706, #dc2626)';
                } else {
                    switchBtn.textContent = '🚀 Activer Qwen4-35B-A3B';
                    switchBtn.style.background = 'linear-gradient(90deg, #2563eb, #059669)';
                }
            }

            const connectionEl = document.querySelector('.header-info p');
            if (connectionEl && status.profiles?.[active]) {
                connectionEl.textContent = `Connexion neurale établie via ${status.profiles[active].model} (${isQwen4 ? 'Qwen4 Hybride' : 'Local Stable'})`;
            }
        },

        async refreshStatus() {
            try {
                const res = await fetch('/api/admin/llm/status');
                if (!res.ok) return;
                const data = await res.json();
                this.render(data);
            } catch (e) {
                console.warn('[LLMRouter UI] Impossible de lire /api/admin/llm/status', e);
            }
        },

        async toggleProfile() {
            if (this.busy) return;
            const current = this.state?.active_profile || 'qwen35-9b';
            const target = current === 'qwen4-35b-a3b' ? 'qwen35-9b' : 'qwen4-35b-a3b';
            const targetLabel = target === 'qwen4-35b-a3b'
                ? 'Qwen4-35B-A3B (arrête Qwen3.5 pour libérer la VRAM/RAM avant chargement)'
                : 'Qwen3.5-9B (Rollback — arrête Qwen4 pour libérer la RAM/VRAM)';

            if (!confirm(`Confirmer le basculement à chaud vers ${targetLabel} ?`)) {
                return;
            }

            this.busy = true;
            const switchBtn = document.getElementById('llm-switch-btn');
            if (switchBtn) {
                switchBtn.disabled = true;
                switchBtn.textContent = '⏳ Basculement mémoire en cours…';
            }
            this._showFeedback(`⏳ Arrêt de l'ancien moteur et chargement de ${target} en cours (jusqu'à 60-120s selon le cache NVMe)…`);

            try {
                const res = await fetch('/api/admin/llm/switch', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({ profile: target })
                });
                const data = await res.json();
                if (res.ok && data.status === 'ok') {
                    if (data.state) this.render(data.state);
                    this._showFeedback(`✅ Moteur basculé avec succès vers ${target}. Ancien modèle déchargé de la mémoire.`);
                    if (window.showToast) window.showToast(`✅ Moteur actif : ${target}`, 'info');
                    await fetchLLMSettings();
                } else {
                    if (data.state) this.render(data.state);
                    this._showFeedback(`❌ Échec du basculement : ${data.error || 'erreur serveur'}`, true);
                    if (window.showToast) window.showToast(`❌ Basculement échoué`, 'error');
                }
            } catch (err) {
                this._showFeedback(`❌ Erreur réseau lors du basculement : ${err.message}`, true);
            } finally {
                this.busy = false;
                await this.refreshStatus();
            }
        },

        async testActiveModel() {
            const btn = document.getElementById('llm-test-btn');
            const modeSel = document.getElementById('llm-test-mode');
            const execProfile = modeSel ? modeSel.value : 'realtime';

            if (btn) {
                btn.disabled = true;
                btn.textContent = '⏳ Test en cours…';
            }
            this._showFeedback(`🧪 Envoi d'un prompt court (${execProfile}) au modèle actif…`);

            try {
                const res = await fetch('/api/admin/llm/test', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({ execution_profile: execProfile })
                });
                const data = await res.json();
                if (res.ok) {
                    const tps = Number(data.tokens_per_sec || 0).toFixed(1);
                    let msg = `✅ [${data.profile} | ${data.execution_profile}] ${data.duration_ms} ms • ${data.completion_tokens} tokens • ${tps} tok/s\nRéponse : ${data.reply}`;
                    if (data.reasoning_preview) {
                        msg += `\n(Raisonnement interne isolé : ${data.reasoning_preview})`;
                    }
                    this._showFeedback(msg, false);
                    await this.refreshStatus();
                } else {
                    this._showFeedback(`❌ Échec du test : ${data.error || 'backend indisponible'}`, true);
                }
            } catch (err) {
                this._showFeedback(`❌ Erreur réseau pendant le test : ${err.message}`, true);
            } finally {
                if (btn) {
                    btn.disabled = false;
                    btn.textContent = '🧪 Tester le modèle actif';
                }
            }
        }
    };

    // Fonction de chargement des settings au démarrage
    async function fetchLLMSettings() {
        try {
            const res = await fetch('/api/llm_settings');
            const settings = await res.json();
            await pixelLLM.init(settings);
            await pixelLLMRouter.refreshStatus();
        } catch (e) {
            console.error("Impossible de charger les paramètres LLM", e);
        }
    }

    // Bouton Enregistrer — construit le payload à partir des 4 sections
    const saveLlmBtn = document.getElementById('save-llm-btn');
    if (saveLlmBtn) {
        saveLlmBtn.addEventListener('click', async () => {
            const mainProvId    = document.getElementById('main-provider')?.value    || 'local-pixel';
            const publishProvId = document.getElementById('publish-provider')?.value || 'onemin';
            const reviewProvId  = document.getElementById('review-provider')?.value  || 'onemin';
            const codeProvId    = document.getElementById('code-provider')?.value    || 'local-pixel';

            const mainProv    = pixelLLM.providers[mainProvId];
            const publishProv = pixelLLM.providers[publishProvId];
            const reviewProv  = pixelLLM.providers[reviewProvId];
            const codeProv    = pixelLLM.providers[codeProvId];

            const mainModel    = document.getElementById('main-model-select')?.value    || '';
            const publishModel = document.getElementById('publish-model-select')?.value || 'gpt-4.1-mini';
            const reviewModel  = document.getElementById('review-model-select')?.value  || 'gpt-4.1-mini';
            const codeModel    = document.getElementById('code-model-select')?.value    || '';

            const isMainCloud    = mainProv?.isCloud || false;
            const activeMode     = isMainCloud ? 'cloud' : 'local';
            const localBaseURL   = isMainCloud ? 'http://127.0.0.1:52625/v1' : (mainProv?.url || 'http://127.0.0.1:52625/v1');
            const cloudBaseURL   = isMainCloud ? mainProv.url : 'https://api.1min.ai/openai/v1';
            const publishBaseURL = publishProv?.url || 'https://api.1min.ai/openai/v1';
            const reviewBaseURL  = reviewProv?.url  || 'https://api.1min.ai/openai/v1';
            const codeBaseURL    = codeProv?.url    || 'http://127.0.0.1:52625/v1';
            const oneMinAPIKey   = document.getElementById('llm-onemin-key')?.value || '';
            const cloudAPIKey    = document.getElementById('llm-cloud-key')?.value  || '';

            try {
                const res = await fetch('/api/llm_settings', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({
                        active_mode:      activeMode,
                        onemin_api_key:   oneMinAPIKey,
                        cloud_api_key:    cloudAPIKey,
                        cloud_base_url:   cloudBaseURL,
                        cloud_model:      isMainCloud ? mainModel : (document.getElementById('llm-cloud-model')?.value || 'gpt-4.1-mini'),
                        local_base_url:   localBaseURL,
                        local_model:      isMainCloud ? (document.getElementById('llm-local-model')?.value || 'qwen3.5:9b') : mainModel,
                        publish_base_url: publishBaseURL,
                        publish_model:    publishModel,
                        review_base_url:  reviewBaseURL,
                        review_model:     reviewModel,
                        code_base_url:    codeBaseURL,
                        code_model:       codeModel
                    })
                });
                const data = await res.json();
                if (data.status === 'ok') {
                    const camCheckbox = document.getElementById('camera-enabled-checkbox');
                    if (camCheckbox) {
                        await saveVisionSettings(camCheckbox.checked, false);
                    }
                    window.showToast("✅ Configuration Multi-LLM & 1min.AI sauvegardée !", "info");
                    fetchLLMSettings();
                } else {
                    window.showToast("Erreur lors de la mise à jour", "error");
                }
            } catch (err) {
                console.error(err);
                window.showToast("Erreur réseau", "error");
            }
        });
    }

    let currentCameraEnabled = true;

    function applyCameraUIState(enabled) {
        currentCameraEnabled = Boolean(enabled);
        const checkbox = document.getElementById('camera-enabled-checkbox');
        const label = document.getElementById('camera-enabled-label');
        const indicator = document.getElementById('vision-live-indicator');
        const toggleBtn = document.getElementById('vision-toggle-btn');

        if (checkbox) {
            checkbox.checked = currentCameraEnabled;
        }
        if (label) {
            label.textContent = currentCameraEnabled ? 'Activée' : 'Éteinte';
            label.style.color = currentCameraEnabled ? '#6ee7b7' : '#fca5a5';
        }
        if (indicator) {
            if (currentCameraEnabled) {
                indicator.textContent = '● Actif';
                indicator.style.background = 'rgba(16,185,129,0.15)';
                indicator.style.borderColor = 'rgba(16,185,129,0.3)';
                indicator.style.color = '#10b981';
                indicator.style.animation = 'pulseGlow 1.8s infinite alternate';
            } else {
                indicator.textContent = '○ Éteinte';
                indicator.style.background = 'rgba(239,68,68,0.15)';
                indicator.style.borderColor = 'rgba(239,68,68,0.3)';
                indicator.style.color = '#fca5a5';
                indicator.style.animation = 'none';
            }
        }
        if (toggleBtn) {
            toggleBtn.textContent = currentCameraEnabled ? 'Éteindre' : 'Allumer';
        }
    }

    async function fetchVisionSettings() {
        try {
            const res = await fetch('/api/vision_settings');
            if (!res.ok) return;
            const data = await res.json();
            applyCameraUIState(data.camera_enabled !== false);
        } catch (err) {
            console.error('Erreur fetchVisionSettings:', err);
        }
    }

    async function saveVisionSettings(enabled, notify = true) {
        try {
            const res = await fetch('/api/vision_settings', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({ camera_enabled: Boolean(enabled) })
            });
            if (!res.ok) {
                if (notify) window.showToast("Erreur lors de la mise à jour de la caméra", "error");
                return;
            }
            const data = await res.json();
            applyCameraUIState(data.camera_enabled);
            const visionDescEl = document.getElementById('vision-desc');
            if (visionDescEl && !data.camera_enabled) {
                visionDescEl.textContent = 'Caméra éteinte (désactivée dans la configuration).';
            }
            if (notify) {
                window.showToast(data.camera_enabled ? "📷 Caméra activée" : "📷 Caméra éteinte", "info");
            }
        } catch (err) {
            console.error(err);
            if (notify) window.showToast("Erreur réseau", "error");
        }
    }

    const camCheckboxEl = document.getElementById('camera-enabled-checkbox');
    if (camCheckboxEl) {
        camCheckboxEl.addEventListener('change', () => {
            saveVisionSettings(camCheckboxEl.checked, true);
        });
    }

    const visionToggleBtnEl = document.getElementById('vision-toggle-btn');
    if (visionToggleBtnEl) {
        visionToggleBtnEl.addEventListener('click', () => {
            saveVisionSettings(!currentCameraEnabled, true);
        });
    }
});

/* ==========================================================================
   🎤 CLASSE VOICE CONTROLLER — STT via Web Speech API + TTS via Piper/Go
   ========================================================================== */
class VoiceController {
    constructor() {
        this.isTtsEnabled     = localStorage.getItem('pixel_tts_enabled')     !== 'false';
        this.isSttEnabled     = localStorage.getItem('pixel_stt_enabled')     !== 'false'; // micro activé (indépendant du TTS)
        this.handsfreeEnabled = localStorage.getItem('pixel_handsfree_enabled') !== 'false';
        this.isListening      = false;
        this.speechQueue      = [];
        this.isSpeakingSentence = false;
        this.isSpeakingSession  = false;
        this.isStreamFinished = false;
        this.speechBuffer     = '';
        this.currentAudio     = null;

        // Vitesse / tonalité TTS
        this.voiceRate  = parseFloat(localStorage.getItem('pixel_tts_rate')  || '1.0');
        this.voicePitch = parseFloat(localStorage.getItem('pixel_tts_pitch') || '1.0');

        // Éléments DOM
        this.speakerBtn      = document.getElementById('speaker-btn');
        this.micBtn          = document.getElementById('mic-btn');
        this.voiceWave       = document.getElementById('voice-wave');
        this.chatForm        = document.getElementById('chat-form');
        this.userInput       = document.getElementById('user-input');
        this.voiceSelect     = document.getElementById('voice-select');
        this.voiceRateInput  = document.getElementById('voice-rate');
        this.voiceRateVal    = document.getElementById('voice-rate-val');
        this.voicePitchInput = document.getElementById('voice-pitch');
        this.voicePitchVal   = document.getElementById('voice-pitch-val');
        this.handsfreeInput  = document.getElementById('voice-handsfree');
        this.handsfreeToggleBtn = document.getElementById('handsfree-toggle-btn');

        this.sttEngine = localStorage.getItem('pixel_stt_engine') || 'browser';

        // Web Speech API
        const SR = window.SpeechRecognition || window.webkitSpeechRecognition;
        if (!SR) {
            this.sttEngine = 'local';
            localStorage.setItem('pixel_stt_engine', 'local');
        }

        if (SR) {
            this.recognition = new SR();
            this.recognition.lang = 'fr-FR';
            this.recognition.continuous = false;       // une phrase à la fois
            this.recognition.interimResults = true;    // résultats en temps réel
            this.recognition.maxAlternatives = 1;
            this._bindRecognitionEvents();
        } else {
            this.recognition = null;
            console.warn('[VoiceController] Web Speech API non disponible dans ce navigateur. Passage en mode Fallback local.');
        }

        // Toujours initialiser les propriétés de fallback pour commuter à la volée
        this.audioChunks = [];
        this.mediaRecorder = null;
        this.mediaStream = null;
        this.maxDurationTimer = null;
        this._isStopping = false; // Guard anti-doublon pour stopListening
        this.isWakeActive = false;
        this.wakeActiveTimer = null;
        this.handsfreeNoWake = false;
        this.speechDetected = false;

        this._setupVoiceSelect();
        this._setupUI();
        this._setupSpeakerSignatureUI();
    }

    /* ── Voix TTS ─────────────────────────────────────────────────────── */
    _setupVoiceSelect() {
        if (!this.voiceSelect) return;
        this.voiceSelect.innerHTML = '';
        const opt = document.createElement('option');
        opt.value = 'fr_FR-siwis-medium';
        opt.textContent = 'Voix féminine Siwis (locale)';
        opt.selected = true;
        this.voiceSelect.appendChild(opt);
        this.voiceSelect.disabled = true;
    }

    /* ── Filtrage du mot-clé d'éveil en mode Mains Libres ─────────────── */
    _extractHandsfreeCommand(text) {
        if (!text) return null;
        const wakeCore = '(?:pixel|pixelle|pixels|picel|picsel|pixl|pixeul|pique[\\s\\-]*sel(?:le)?|pic[\\s\\-]*sel(?:le)?|pik[\\s\\-]*sel(?:le)?|excel|exel|axel|axelle|accel|bruxelles|pixar|picasso|pix|pics|fixel|bixel|bicelle|bicel|xl)';
        const wakeRegex = new RegExp(`^(?:[\\s,:\\-\\.\\!\\?]*(?:hey|ok|dis|salut|bonjour|bonsoir|coucou|dis-moi)\\s+)?${wakeCore}\\b[\\s,:\\-\\.\\!\\?]*(.*)`, 'is');
        const wakeMatch = text.match(wakeRegex);
        if (!wakeMatch) return null;
        let cleaned = wakeMatch[1].trim();
        cleaned = cleaned.replace(/[\s,:\-\.\!\?]*(?:envoi|envoyer|envoie)[\s,:\-\.\!\?]*$/i, '').trim();
        return cleaned;
    }

    /* ── Événements Recognition ───────────────────────────────────────── */
    _bindRecognitionEvents() {
        this.recognition.onstart = () => {
            this.recognitionStartTime = Date.now();
            this.hasSpeechStarted = false;
        };

        // Résultat intermédiaire → affichage en temps réel dans le champ
        this.recognition.onresult = (event) => {
            if (this._isStopping) return;
            if (this.isSpeakingSession || this.isSpeakingSentence || this.currentAudio) {
                console.log("[VoiceController] Ignorer le résultat de reconnaissance car Pixel parle/répond.");
                this.stopListening();
                return;
            }
            this.hasSpeechStarted = true;
            let interim = '';
            let final   = '';
            for (let i = event.resultIndex; i < event.results.length; i++) {
                const t = event.results[i][0].transcript;
                if (event.results[i].isFinal) final += t;
                else interim += t;
            }

            if (this.handsfreeEnabled) {
                if (!final) {
                    const interimCmd = this._extractHandsfreeCommand(interim);
                    if (this.userInput && interimCmd !== null) {
                        this.userInput.disabled = false;
                        this.userInput.value = interimCmd || 'Pixel...';
                    }
                    return;
                }

                const cmd = this._extractHandsfreeCommand(final);
                if (cmd === null) {
                    console.log("[VoiceController] Mains-libres : transcription ignorée (absence du mot-clé 'Pixel') :", final);
                    if (this.userInput) {
                        this.userInput.value = '';
                        this.userInput.placeholder = '🎤 Dites « Pixel » suivi de votre demande...';
                    }
                    return;
                }

                if (!cmd) {
                    if (this.userInput) {
                        this.userInput.value = '';
                        this.userInput.placeholder = '🎤 Pixel : Oui ? Je vous écoute...';
                    }
                    return;
                }

                if (this.userInput) {
                    this.userInput.disabled = false;
                    this.userInput.value = cmd;
                }

                setTimeout(() => {
                    if (this.chatForm && this.userInput && this.userInput.value.trim()) {
                        const submitBtn = this.chatForm.querySelector('button[type="submit"]');
                        if (submitBtn) submitBtn.click();
                        else this.chatForm.dispatchEvent(new Event('submit', { cancelable: true }));
                    }
                }, 300);
                return;
            }

            if (this.userInput) {
                this.userInput.disabled = false;
                this.userInput.value = final || interim;
            }
        };

        this.recognition.onspeechstart = () => {
            console.log('[VoiceController] Voix détectée.');
            this.hasSpeechStarted = true;
        };

        this.recognition.onend = () => {
            this._stopListeningUI();

            // Mode mains-libres : relancer l'écoute tant que Pixel ne parle pas
            if (this.handsfreeEnabled && !this.isSpeakingSession && !this.isSpeakingSentence && !this.currentAudio) {
                setTimeout(() => {
                    if (!this.isListening && !this.isSpeakingSession) this.startListening(true);
                }, 400);
            }
        };

        this.recognition.onerror = (event) => {
            if (event.error !== 'no-speech' && event.error !== 'aborted') {
                console.warn('[VoiceController] Statut reconnaissance web :', event.error);
                if (event.error === 'not-allowed') {
                    if (window.appendMessage) {
                        window.showToast('⚠️ Microphone refusé — autorisez l\'accès dans les paramètres du navigateur', 'warning');
                    }
                }
            }
            this._stopListeningUI();

            // Relancer automatiquement en mode mains-libres après un court silence
            if (this.handsfreeEnabled && !this.isSpeakingSession && event.error !== 'not-allowed') {
                setTimeout(() => {
                    if (!this.isListening && !this.isSpeakingSession) this.startListening(true);
                }, 600);
            }
        };
    }

    /* ── UI ───────────────────────────────────────────────────────────── */
    _setupUI() {
        // Bouton haut-parleur — contrôle UNIQUEMENT le TTS (voix de Pixel)
        if (this.speakerBtn) {
            this._updateSpeakerBtn();
            this.speakerBtn.addEventListener('click', () => {
                this.isTtsEnabled = !this.isTtsEnabled;
                localStorage.setItem('pixel_tts_enabled', this.isTtsEnabled);
                this._updateSpeakerBtn();
                if (!this.isTtsEnabled) this.stopSpeaking();
            });
        }

        // Bouton micro — clic pour démarrer / arrêter (contrôle UNIQUEMENT le STT, pas le TTS)
        if (this.micBtn) {
            this.micBtn.addEventListener('click', () => {
                if (this.isListening) this.stopListening();
                else this.startListening(false); // false = déclenché manuellement, ne coupe pas le TTS
            });
        }

        // Curseur vitesse
        if (this.voiceRateInput && this.voiceRateVal) {
            this.voiceRateInput.value = this.voiceRate;
            this.voiceRateVal.textContent = `${this.voiceRate.toFixed(1)}x`;
            this.voiceRateInput.addEventListener('input', () => {
                this.voiceRate = parseFloat(this.voiceRateInput.value);
                this.voiceRateVal.textContent = `${this.voiceRate.toFixed(1)}x`;
                localStorage.setItem('pixel_tts_rate', this.voiceRate);
            });
        }

        // Curseur tonalité
        if (this.voicePitchInput && this.voicePitchVal) {
            this.voicePitchInput.value = this.voicePitch;
            this.voicePitchVal.textContent = `${this.voicePitch.toFixed(1)}`;
            this.voicePitchInput.addEventListener('input', () => {
                this.voicePitch = parseFloat(this.voicePitchInput.value);
                this.voicePitchVal.textContent = `${this.voicePitch.toFixed(1)}`;
                localStorage.setItem('pixel_tts_pitch', this.voicePitch);
            });
        }

        // Checkbox mains-libres
        if (this.handsfreeInput) {
            this.handsfreeInput.checked = this.handsfreeEnabled;
            this.handsfreeInput.addEventListener('change', () => {
                this.setHandsfree(this.handsfreeInput.checked);
            });
        }

        // Bouton bascule mains-libres / clavier seul
        if (this.handsfreeToggleBtn) {
            this._updateHandsfreeUI();
            this.handsfreeToggleBtn.addEventListener('click', () => {
                const newState = !this.handsfreeEnabled;
                this.setHandsfree(newState);
                window.showToast(newState ? "Mode mains-libres activé" : "Mode clavier seul activé", "info");
            });
        }

        // Sélecteur de moteur STT
        this.sttEngineSelect = document.getElementById('stt-engine-select');
        if (this.sttEngineSelect) {
            this.sttEngineSelect.value = this.sttEngine;
            
            // Si le navigateur ne supporte pas l'API native (Firefox), désactiver l'option
            const SR = window.SpeechRecognition || window.webkitSpeechRecognition;
            if (!SR) {
                const browserOpt = this.sttEngineSelect.querySelector('option[value="browser"]');
                if (browserOpt) browserOpt.disabled = true;
                this.sttEngineSelect.value = 'local';
            }
            
            this.sttEngineSelect.addEventListener('change', () => {
                this.sttEngine = this.sttEngineSelect.value;
                localStorage.setItem('pixel_stt_engine', this.sttEngine);
                console.log('[VoiceController] Commutation moteur STT :', this.sttEngine);
                this.stopListening();
            });
        }
    }

    _updateSpeakerBtn() {
        if (!this.speakerBtn) return;
        if (this.isTtsEnabled) this.speakerBtn.classList.add('active');
        else this.speakerBtn.classList.remove('active');
    }

    setHandsfree(enabled) {
        this.handsfreeEnabled = enabled;
        localStorage.setItem('pixel_handsfree_enabled', enabled);
        if (this.handsfreeInput) {
            this.handsfreeInput.checked = enabled;
        }
        this._updateHandsfreeUI();
        if (!enabled) {
            this.stopListening();
        }
    }

    _updateHandsfreeUI() {
        if (!this.handsfreeToggleBtn) return;
        if (this.handsfreeEnabled) {
            this.handsfreeToggleBtn.classList.add('active');
            this.handsfreeToggleBtn.title = "Mode Mains Libres Actif (cliquer pour forcer Clavier Seul)";
            this.handsfreeToggleBtn.innerHTML = `
                <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="18" height="18">
                    <path d="M12 2a3 3 0 0 0-3 3v7a3 3 0 0 0 6 0V5a3 3 0 0 0-3-3Z"/>
                    <path d="M19 10v2a7 7 0 0 1-14 0v-2"/>
                    <path d="M12 19v4M8 23h8"/>
                    <path d="M17 5h4M17 9h2M7 5H3M5 9H3" stroke-dasharray="2 2"/>
                </svg>
            `;
        } else {
            this.handsfreeToggleBtn.classList.remove('active');
            this.handsfreeToggleBtn.title = "Mode Clavier Seul Actif (cliquer pour activer Mains Libres)";
            this.handsfreeToggleBtn.innerHTML = `
                <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="18" height="18">
                    <rect x="2" y="4" width="20" height="16" rx="2" ry="2"/>
                    <path d="M6 8h.01M10 8h.01M14 8h.01M18 8h.01M6 12h.01M10 12h.01M14 12h.01M18 12h.01M7 16h10"/>
                </svg>
            `;
        }
    }

    /* ── STT ───────────────────────────────────────────────── */
    async getAudioContext() {
        if (!this.audioCtx || this.audioCtx.state === 'closed') {
            this.audioCtx = new (window.AudioContext || window.webkitAudioContext)();
        }
        if (this.audioCtx.state === 'suspended') {
            try {
                await this.audioCtx.resume();
            } catch (e) {
                console.warn('[VoiceController] Impossible de reprendre AudioContext:', e);
            }
        }
        return this.audioCtx;
    }

    // fromHandsfree : true = appel automatique depuis le système mains-libres (coupe le TTS pour éviter l'echo)
    //                 false = clic manuel de l'utilisateur (le TTS continue si activé)
    async startListening(fromHandsfree = false) {
        if (fromHandsfree && (this.isSpeakingSession || this.isSpeakingSentence || this.currentAudio)) {
            console.log("[VoiceController] Refus de démarrer l'écoute automatique mains-libres pendant que Pixel parle.");
            return;
        }

        this.stopSpeaking();

        // Réinitialiser le guard anti-doublon à chaque nouvelle session d'écoute
        this._isStopping = false;

        // Réactiver le champ texte
        if (this.userInput) {
            this.userInput.disabled = false;
            this.userInput.value = '';
            this.userInput.placeholder = this.isWakeActive
                ? '🎤 Pixel vous écoute... Posez votre question.'
                : (this.handsfreeEnabled ? this._passivePlaceholder() : '🎤 Parlez maintenant...');
        }

        // Si le mode navigateur cloud est configuré, sauf si Phase 2 (signature vocale sans mot-clé) nécessite l'audio local ONNX
        if (this.sttEngine === 'browser' && this.recognition && !(this.handsfreeEnabled && this.handsfreeNoWake)) {
            try {
                this.recognition.start();
                this.isListening = true;
                this._startListeningUI();
            } catch (e) {
                console.warn('[VoiceController] Recognition déjà active :', e.message);
            }
            return;
        }

        // Moteur local (MediaRecorder -> backend Whisper)
        this.audioChunks = [];
        try {
            const stream = await navigator.mediaDevices.getUserMedia({
                audio: {
                    echoCancellation: true,
                    noiseSuppression: true,
                    autoGainControl: true
                }
            });
            this.mediaStream = stream;

            let options = {};
            if (typeof MediaRecorder.isTypeSupported === 'function') {
                if (MediaRecorder.isTypeSupported('audio/webm')) {
                    options.mimeType = 'audio/webm';
                } else if (MediaRecorder.isTypeSupported('audio/ogg')) {
                    options.mimeType = 'audio/ogg';
                } else if (MediaRecorder.isTypeSupported('audio/mp4')) {
                    options.mimeType = 'audio/mp4';
                }
            }
            this.mediaRecorder = new MediaRecorder(stream, options);

            this.mediaRecorder.ondataavailable = (event) => {
                if (event.data && event.data.size > 0) {
                    this.audioChunks.push(event.data);
                }
            };

            this.mediaRecorder.onstop = () => {
                this.uploadAudioAndTranscribe();
            };

            this.mediaRecorder.start();
            this.recordingStartTime = Date.now();
            this.isListening = true;
            this._startListeningUI();

            // Auto-refresh silencieux après 10s max (ou 6s en écoute active) si aucune voix détectée
            const maxDurationMs = this.isWakeActive ? 6000 : 10000;
            this.maxDurationTimer = setTimeout(() => {
                if (this.isListening) {
                    console.log(`[VoiceController] Auto-refresh buffer après ${maxDurationMs/1000}s sans voix.`);
                    this.stopListening();
                }
            }, maxDurationMs);

            // Détecter la fin de parole via le volume (VAD robuste)
            await this.setupSilenceDetection(stream);

        } catch (err) {
            console.error("Impossible d'accéder au microphone :", err);
            this.handsfreeEnabled = false;
            if (this.handsfreeInput) this.handsfreeInput.checked = false;
            localStorage.setItem('pixel_handsfree_enabled', 'false');

            if (window.appendMessage) {
                window.showToast('⚠️ Micro inaccessible : ' + err.message, 'warning');
            }
            this.stopListeningUI();
        }
    }

    stopListening() {
        if (this._isStopping) return;
        this._isStopping = true;

        // Arrêter l'analyseur VAD
        this.isSilenceDetectionActive = false;
        if (this.source) {
            try { this.source.disconnect(); } catch(e) {}
            this.source = null;
        }
        if (this.analyser) {
            try { this.analyser.disconnect(); } catch(e) {}
            this.analyser = null;
        }

        if (this.recognition && this.isListening) {
            try { this.recognition.abort(); } catch(e) {}
        }
        if (this.mediaRecorder && this.isListening) {
            try { this.mediaRecorder.stop(); } catch(e) {}
            if (this.mediaStream) {
                this.mediaStream.getTracks().forEach(track => track.stop());
            }
        }
        if (this.maxDurationTimer) {
            clearTimeout(this.maxDurationTimer);
            this.maxDurationTimer = null;
        }
        this._stopListeningUI();
    }

    _startListeningUI() {
        if (this.micBtn)    this.micBtn.classList.add('listening');
        if (this.chatForm)  this.chatForm.classList.add('listening-glow');
        if (this.voiceWave) {
            this.voiceWave.style.display = 'flex';
            setTimeout(() => this.voiceWave.style.opacity = '1', 10);
        }
    }

    _stopListeningUI() {
        this.isListening = false;
        if (this.userInput && !this.isWakeActive) {
            this.userInput.placeholder = this.handsfreeEnabled
                ? '🎤 Dites « Pixel » pour activer l\'écoute...'
                : 'Écrivez un message ou parlez...';
        }
        if (this.micBtn)    this.micBtn.classList.remove('listening');
        if (this.chatForm)  this.chatForm.classList.remove('listening-glow');
        if (this.voiceWave) {
            this.voiceWave.style.opacity = '0';
            setTimeout(() => { if (!this.isListening) this.voiceWave.style.display = 'none'; }, 300);
        }
    }

    // Alias conservés pour compatibilité avec le code existant
    stopListeningUI() { this._stopListeningUI(); }

    async setupSilenceDetection(stream) {
        try {
            const audioCtx = await this.getAudioContext();
            this.analyser = audioCtx.createAnalyser();
            this.source = audioCtx.createMediaStreamSource(stream);

            this.source.connect(this.analyser);
            this.analyser.fftSize = 1024;

            const timeData = new Float32Array(this.analyser.fftSize);

            let silenceStart        = null;
            let speechStartTime     = null;
            let speechDetected      = false;
            let noiseFloor          = 0.015;
            let silenceFrameCount   = 0;
            const SILENCE_HYSTERESIS = 4; // ~60ms

            this.speechDetected = false;
            this.isSilenceDetectionActive = true;
            const minSpeechMs = 250;

            const checkVolume = () => {
                if (!this.isSilenceDetectionActive || !this.isListening) return;

                this.analyser.getFloatTimeDomainData(timeData);

                // Calcul du vrai RMS temporel (amplitude de -1.0 à +1.0)
                let sumSquares = 0;
                for (let i = 0; i < timeData.length; i++) {
                    sumSquares += timeData[i] * timeData[i];
                }
                const rms = Math.sqrt(sumSquares / timeData.length);

                // Adaptation lente du bruit de fond quand l'utilisateur ne parle pas encore
                if (!speechDetected) {
                    noiseFloor = noiseFloor * 0.96 + Math.min(rms, 0.04) * 0.04;
                }

                // Seuil dynamique : minimum 0.032, ou 2.2x le bruit de fond mesuré
                const threshold = Math.max(0.032, noiseFloor * 2.2);

                if (rms > threshold) {
                    if (!speechDetected) speechStartTime = Date.now();
                    speechDetected      = true;
                    this.speechDetected = true;
                    silenceStart        = null;
                    silenceFrameCount   = 0;

                    // Barge-in : interruption uniquement en mode manuel (évite que la musique coupe Pixel en mains-libres)
                    if (!this.handsfreeEnabled && (this.isSpeakingSession || this.isSpeakingSentence || this.currentAudio)) {
                        console.log("[VoiceController] Barge-in : interruption vocale utilisateur");
                        this.stopSpeaking();
                    }
                } else if (speechDetected) {
                    silenceFrameCount++;
                    if (silenceFrameCount >= SILENCE_HYSTERESIS) {
                        if (silenceStart === null) {
                            silenceStart = Date.now();
                        } else {
                            const silenceDuration = Date.now() - silenceStart;
                            const speechDuration  = silenceStart - (speechStartTime || silenceStart);

                            // Délais de silence réactifs : 1.1s en écoute active, 0.5s pour mot-clé court
                            const baseDelay    = this.isWakeActive ? 1100 : (this.handsfreeEnabled ? (speechDuration < 1200 ? 500 : 1050) : 900);
                            const silenceDelay = speechDuration > 3000 ? baseDelay + 400 : baseDelay;

                            if (silenceDuration > silenceDelay && speechDuration > minSpeechMs) {
                                console.log(`[VoiceController] VAD RMS : fin de phrase (${speechDuration}ms parole, ${silenceDuration}ms silence, rms=${rms.toFixed(4)}, seuil=${threshold.toFixed(4)}) → Transcription`);
                                this.stopListening();
                                return;
                            }
                        }
                    }
                }
                requestAnimationFrame(checkVolume);
            };
            checkVolume();
        } catch (e) {
            console.warn('[VoiceController] VAD non disponible :', e);
        }
    }

    async uploadAudioAndTranscribe() {
        if (!this.speechDetected) {
            // Aucune voix détectée pendant la session (auto-refresh silencieux)
            this.audioChunks = [];
            if (this.handsfreeEnabled && !this.isSpeakingSession) {
                setTimeout(() => this.startListening(true), 50);
            }
            return;
        }

        if (this.audioChunks.length === 0) {
            if (this.handsfreeEnabled && !this.isSpeakingSession) {
                setTimeout(() => this.startListening(true), 100);
            }
            return;
        }

        // Si Pixel est déjà en train de parler ou de répondre, ignorer la transcription
        if (this.isSpeakingSession || this.isSpeakingSentence || this.currentAudio) {
            console.log("[VoiceController] Pixel répond déjà. On ignore la transcription de l'audio résiduel.");
            this.audioChunks = [];
            return;
        }

        const chunks = this.audioChunks.splice(0);
        const recordingDuration = Date.now() - (this.recordingStartTime || 0);

        if (recordingDuration < 500) {
            console.log(`[VoiceController] Enregistrement trop court (${recordingDuration}ms), ignoré.`);
            if (this.handsfreeEnabled && !this.isSpeakingSession) {
                setTimeout(() => this.startListening(true), 100);
            }
            return;
        }

        const mimeType = (this.mediaRecorder && this.mediaRecorder.mimeType) || 'audio/webm';
        const audioBlob = new Blob(chunks, { type: mimeType });
        const formData = new FormData();
        formData.append('file', audioBlob, 'mic.webm');

        if (this.userInput) {
            this.userInput.value = "... (Pixel décode votre voix) ...";
        }

        try {
            const response = await fetch('/api/voice/transcribe', {
                method: 'POST',
                headers: { 'X-Pixel-Device': 'web' },
                body: formData
            });

            if (!response.ok) {
                throw new Error("Le serveur local Go a renvoyé une erreur de transcription");
            }

            const data = await response.json();
            if (typeof data.handsfree_no_wake === 'boolean') {
                this._syncHandsfreeNoWake(data.handsfree_no_wake);
            }
            if (data.speaker_available) {
                console.log(`[VoiceController] Signature vocale: owner=${data.is_owner} score=${Number(data.speaker_score || 0).toFixed(3)} mode=${data.speaker_mode} reason=${data.speaker_reason} intent=${data.address_intent} accept=${data.should_accept}`);
                this._renderSpeakerObservation(data);
            }
            if (this.userInput) {
                if (data.text && data.text.trim()) {
                    const cleaned = data.text.trim();

                    // Filtrer les hallucinations
                    const isHallucination = cleaned.length < 3 || /^(.{10,50})\1{2,}/.test(cleaned);
                    if (isHallucination) {
                        console.warn("[VoiceController] Hallucination Whisper ignorée:", cleaned);
                        this.userInput.value = "";
                        if (this.handsfreeEnabled && !this.isSpeakingSession) {
                            setTimeout(() => this.startListening(true), 100);
                        }
                        return;
                    }

                    if (this.handsfreeEnabled) {
                        if (this.isSpeakingSession || this.isSpeakingSentence || this.currentAudio) {
                            console.warn("[VoiceController] Pixel a commencé à parler pendant la transcription. Annulation de l'envoi.");
                            this.userInput.value = "";
                            return;
                        }

                        // 1. Si en écoute active (mot-clé déjà validé)
                        if (this.isWakeActive) {
                            const wakeCoreRegex = /\b(?:pixel|pixelle|pixels|picel|picsel|pixl|pixeul|pique[\s\-]*sel(?:le)?|pic[\s\-]*sel(?:le)?|pik[\s\-]*sel(?:le)?|excel|exel|axel|axelle|accel|bruxelles|pixar|picasso|pix|pics|fixel|bixel|bicelle|bicel|xl)\b/gi;
                            const textWithoutWake = cleaned.replace(wakeCoreRegex, '').replace(/[\s,\.\!\?:;…\-_]+/g, '').trim();
                            
                            if (textWithoutWake.length === 0) {
                                // Répétition du mot-clé en écoute active : prolonger l'écoute active
                                console.log("[VoiceController] Répétition mot-clé en écoute active :", cleaned);
                                if (this.wakeActiveTimer) clearTimeout(this.wakeActiveTimer);
                                this.wakeActiveTimer = setTimeout(() => {
                                    this.isWakeActive = false;
                                    if (this.userInput) this.userInput.placeholder = "🎤 Dites « Pixel » pour activer l'écoute...";
                                }, 25000);
                                this.userInput.value = "";
                                this.userInput.placeholder = "🎤 Pixel vous écoute... Posez votre question.";
                                if (!this.isSpeakingSession) {
                                    setTimeout(() => this.startListening(true), 100);
                                }
                                return;
                            }

                            // Nettoyer mot-clé de tête éventuel
                            const leadWakeRegex = /^[\s,:\-\.\!\?]*(?:(?:hey|ok|dis|salut|bonjour|bonsoir|coucou|dis-moi)\s+)?(?:pixel|pixelle|pixels|picel|picsel|pixl|pixeul|pique[\s\-]*sel(?:le)?|pic[\s\-]*sel(?:le)?|pik[\s\-]*sel(?:le)?|excel|exel|axel|axelle|accel|bruxelles|pixar|picasso|pix|pics|fixel|bixel|bicelle|bicel|xl)\b[\s,:\-\.\!\?]*/i;
                            let cmd = cleaned.replace(leadWakeRegex, '').replace(/[\s,:\-\.\!\?]*(?:envoi|envoyer|envoie)[\s,:\-\.\!\?]*$/i, '').trim();
                            if (!cmd) cmd = cleaned;

                            console.log('[VoiceController] Mode mains-libres (écoute active) : envoi de la commande :', cmd);
                            this.isWakeActive = false;
                            if (this.wakeActiveTimer) clearTimeout(this.wakeActiveTimer);
                            this.userInput.value = cmd;
                            setTimeout(() => {
                                if (this.chatForm && this.userInput && this.userInput.value.trim() === cmd) {
                                    const submitBtn = this.chatForm.querySelector('button[type="submit"]');
                                    if (submitBtn) {
                                        submitBtn.click();
                                    } else {
                                        this.chatForm.dispatchEvent(new Event('submit', { cancelable: true }));
                                    }
                                }
                            }, 300);
                            return;
                        }

                        // 2. Veille passive : Phase 2 (Signature vocale sans mot-clé) ou Phase 1 (Mot-clé)
                        let cmd = this._extractHandsfreeCommand(cleaned);
                        if (this.handsfreeNoWake && typeof data.should_accept === 'boolean') {
                            if (!data.should_accept) {
                                console.log(`[VoiceController] Signature vocale / filtre refusé (intent=${data.address_intent}, score=${Number(data.speaker_score || 0).toFixed(3)}):`, cleaned);
                                this.userInput.value = "";
                                this.userInput.placeholder = this._passivePlaceholder();
                                if (!this.isSpeakingSession) {
                                    setTimeout(() => this.startListening(true), 100);
                                }
                                return;
                            }
                            if (cmd === null) {
                                cmd = cleaned.replace(/[\s,:\-\.\!\?]*(?:envoi|envoyer|envoie)[\s,:\-\.\!\?]*$/i, '').trim();
                                console.log(`[VoiceController] Commande sans mot-clé acceptée (${data.address_intent}) :`, cmd);
                            }
                        } else if (cmd === null) {
                            console.log("[VoiceController] Mains-libres : transcription ignorée (absence du mot-clé 'Pixel') :", cleaned);
                            this.userInput.value = "";
                            this.userInput.placeholder = this._passivePlaceholder();
                            if (!this.isSpeakingSession) {
                                setTimeout(() => this.startListening(true), 100);
                            }
                            return;
                        }

                        if (!cmd) {
                            // Mot d'éveil prononcé seul ("Pixel") → Déclencher l'écoute active de 25s
                            console.log("[VoiceController] Mot-clé 'Pixel' détecté seul → Écoute active 25s");
                            this.isWakeActive = true;
                            if (this.wakeActiveTimer) clearTimeout(this.wakeActiveTimer);
                            this.wakeActiveTimer = setTimeout(() => {
                                console.log("[VoiceController] Expiration du délai d'écoute active (25s)");
                                this.isWakeActive = false;
                                if (this.userInput) this.userInput.placeholder = "🎤 Dites « Pixel » pour activer l'écoute...";
                            }, 25000);
                            this.userInput.value = "";
                            this.userInput.placeholder = "🎤 Pixel vous écoute... Posez votre question.";
                            if (!this.isSpeakingSession) {
                                setTimeout(() => this.startListening(true), 100);
                            }
                            return;
                        }

                        // Mot-clé + commande prononcés d'une traite
                        this.userInput.value = cmd;
                        console.log('[VoiceController] Mode mains-libres : envoi automatique de la commande directe :', cmd);
                        setTimeout(() => {
                            if (this.chatForm && this.userInput && this.userInput.value.trim() === cmd) {
                                const submitBtn = this.chatForm.querySelector('button[type="submit"]');
                                if (submitBtn) {
                                    submitBtn.click();
                                } else {
                                    this.chatForm.dispatchEvent(new Event('submit', { cancelable: true }));
                                }
                            }
                        }, 300);
                    } else {
                        this.userInput.value = cleaned;
                        this.userInput.focus();
                        this.userInput.select();
                        this.userInput.style.outline = '2px solid #f59e0b';
                        this.userInput.style.boxShadow = '0 0 8px rgba(245,158,11,0.5)';
                        const clearStyle = () => {
                            this.userInput.style.outline = '';
                            this.userInput.style.boxShadow = '';
                        };
                        this.userInput.addEventListener('keydown', clearStyle, { once: true });
                        this.userInput.addEventListener('input', clearStyle, { once: true });
                        console.log('[VoiceController] Transcription prête pour correction :', cleaned);
                    }
                } else {
                    this.userInput.value = "";
                    if (this.isWakeActive) {
                        this.userInput.placeholder = "🎤 Pixel vous écoute... Posez votre question.";
                        if (this.handsfreeEnabled && !this.isSpeakingSession) {
                            setTimeout(() => this.startListening(true), 100);
                        }
                    } else {
                        if (this.handsfreeEnabled && !this.isSpeakingSession) {
                            setTimeout(() => this.startListening(true), 100);
                        }
                    }
                }
            }
        } catch (err) {
            console.error("Échec de la transcription locale Go :", err);
            if (this.userInput) this.userInput.value = "";
            if (window.appendMessage) {
                window.showToast('⚠️ Échec transcription : ' + err.message, 'error');
            }
            // En cas d'erreur de communication, relancer en mains-libres après un court délai
            if (this.handsfreeEnabled && !this.isSpeakingSession) {
                setTimeout(() => this.startListening(true), 2000);
            }
        }
    }

    /* ── TTS (inchangé — Piper/Go) ────────────────────────────────────── */
    summarizeTaskFailureForTts(text) {
        if (!text) return null;
        const lower = text.toLowerCase();
        if (
            lower.includes('publication bloquée') ||
            lower.includes('problème lors de la publication') ||
            lower.includes('publication annulée') ||
            lower.includes('publication refusée') ||
            lower.includes("n'a pas été publié") ||
            lower.includes("n'a pas pu être publié") ||
            lower.includes('échec de la rédaction') ||
            lower.includes('échec de la révision') ||
            lower.includes('échec de la publication') ||
            lower.includes("rejet par l'agent vérificateur") ||
            (lower.includes('échec de la tâche') && (lower.includes('publication') || lower.includes('article') || lower.includes('rédaction') || lower.includes('audit') || lower.includes('vérification')))
        ) {
            return 'Marcelo, une tâche de publication est en échec. Il faudra vérifier plus tard.';
        }
        if (
            lower.includes('erreur durant la lecture mpv') ||
            lower.includes('impossible de démarrer mpv') ||
            lower.includes('impossible de lancer la musique') ||
            lower.includes('impossible de lancer la première musique') ||
            lower.includes("mpv s'est arrêté avec une erreur") ||
            (lower.includes('échec de la tâche') && (lower.includes('lecture de') || lower.includes('radio auto') || lower.includes('mpv') || lower.includes('musique')))
        ) {
            return 'Marcelo, il y a un problème avec la lecture mpv.';
        }
        if (
            lower.includes('échec de la tâche') ||
            lower.includes("échec de l'exécution") ||
            lower.includes("échec de l'audit") ||
            text.trimStart().startsWith('❌') ||
            text.trimStart().startsWith('🛑')
        ) {
            return 'Marcelo, une tâche est en échec. Il faudra vérifier plus tard.';
        }
        return null;
    }

    cleanTtsSentence(sentence) {
        return sentence
            .replace(/<thought>[\s\S]*?<\/thought>/g, '')
            .replace(/<[^>]+>/g, '')
            .replace(/\*\*|\*|`|###|##|#/g, '')
            .replace(/(?:^|(?<=\s))(?:h+m+|h+u+m+|e+u+h+)\b[\s,\.\!\?:;…]*/gi, '')
            .trim();
    }

    startSpeechSession() {
        this.stopListening();
        this.stopSpeaking();
        this.isSpeakingSession = true;
        this.speechQueue      = [];
        this.speechBuffer     = '';
        this.isSpeakingSentence = false;
        this.isStreamFinished = false;
        this.ttsSummaryApplied = false;
        if (this.isTtsEnabled) {
            fetch('/api/media/duck?active=true&volume=18').catch(() => {});
        }
    }

    setActiveChatAbortController(controller) {
        this.activeChatAbortController = controller;
    }

    enqueueBridge(soundUrl) {
        if (!this.isTtsEnabled || this.isStreamFinished) return;
        // Ne pas jouer d'alerte si la vraie réponse a déjà commencé à parler ou est en file
        if (this.speechQueue.length > 0 || this.isSpeakingSentence || this.speechBuffer.trim().length > 0) {
            return;
        }
        this._playModernThinkingChime(soundUrl || '/api/sounds/bridge');
    }

    _playModernThinkingChime(soundUrl) {
        try {
            if (!this._bridgeAudioEl || this._bridgeAudioUrl !== soundUrl) {
                this._bridgeAudioUrl = soundUrl;
                this._bridgeAudioEl = new Audio(soundUrl);
                this._bridgeAudioEl.volume = 0.45;
            }
            this._bridgeAudioEl.currentTime = 0;
            const playPromise = this._bridgeAudioEl.play();
            if (playPromise && typeof playPromise.catch === 'function') {
                playPromise.catch(() => this._playWebAudioThinkingChime());
            }
        } catch (e) {
            this._playWebAudioThinkingChime();
        }
    }

    _playWebAudioThinkingChime() {
        try {
            const AudioCtx = window.AudioContext || window.webkitAudioContext;
            if (!AudioCtx) return;
            if (!this._earconCtx) this._earconCtx = new AudioCtx();
            const ctx = this._earconCtx;
            if (ctx.state === 'suspended') ctx.resume().catch(() => {});
            const now = ctx.currentTime;

            const playTone = (freq, startOffset, dur, peakGain) => {
                const osc = ctx.createOscillator();
                const gain = ctx.createGain();
                osc.type = 'sine';
                osc.frequency.setValueAtTime(freq, now + startOffset);
                gain.gain.setValueAtTime(0.0001, now + startOffset);
                gain.gain.exponentialRampToValueAtTime(peakGain, now + startOffset + 0.015);
                gain.gain.exponentialRampToValueAtTime(0.0001, now + startOffset + dur);
                osc.connect(gain);
                gain.connect(ctx.destination);
                osc.start(now + startOffset);
                osc.stop(now + startOffset + dur + 0.02);
            };

            // Accord ambiant E5 -> B5 + F#6 discret et moderne
            playTone(659.25, 0.0, 0.24, 0.14);
            playTone(987.77, 0.09, 0.32, 0.14);
            playTone(1479.98, 0.09, 0.22, 0.035);
        } catch (e) {
            // Ignorer si AudioContext bloqué par le navigateur
        }
    }

    feedChunk(chunk) {
        if (!this.isTtsEnabled || this.ttsSummaryApplied) return;
        this.speechBuffer += chunk;

        const summary = this.summarizeTaskFailureForTts(this.speechBuffer);
        if (summary !== null && this.speechBuffer.trim() !== summary) {
            this.speechQueue = [];
            this.speechBuffer = summary;
            this.ttsSummaryApplied = true;
        }

        while (true) {
            let boundary = -1;
            for (let i = 0; i < this.speechBuffer.length; i++) {
                const c = this.speechBuffer[i];
                if (c === '.' || c === '?' || c === '!' || c === '\n') {
                    if (c === '.' && i + 1 < this.speechBuffer.length && /\d/.test(this.speechBuffer[i+1])) continue;
                    boundary = i;
                    break;
                }
            }

            if (boundary !== -1) {
                let sentence = this.cleanTtsSentence(this.speechBuffer.substring(0, boundary + 1));
                this.speechBuffer = this.speechBuffer.substring(boundary + 1);
                if (sentence.length > 1) {
                    this.speechQueue.push(sentence);
                    this._playNext();
                }
            } else {
                break;
            }
        }
    }

    finalizeSpeech() {
        this.isStreamFinished = true;
        if (!this.isTtsEnabled) {
            this.isSpeakingSession = false;
            fetch('/api/media/duck?active=false').catch(() => {});
            if (this.handsfreeEnabled && !this.isListening) {
                setTimeout(() => {
                    if (!this.isListening && !this.isSpeakingSession) this.startListening(true);
                }, 1000);
            }
            return;
        }
        const remaining = this.cleanTtsSentence(this.speechBuffer);
        if (remaining.length > 1) this.speechQueue.push(remaining);
        this.speechBuffer = '';
        this._playNext();
    }

    _playNext() {
        if (!this.isTtsEnabled || this.isSpeakingSentence) return;

        if (this.speechQueue.length === 0) {
            if (this.isStreamFinished && !this.currentAudio) {
                this.isSpeakingSession = false;
                fetch('/api/media/duck?active=false').catch(() => {});
                // Mains-libres : relancer l'écoute après que Pixel a fini de parler
                if (this.handsfreeEnabled && !this.isListening) {
                    setTimeout(() => {
                        if (!this.currentAudio && !this.isListening && !this.isSpeakingSession) this.startListening(true); // true = mains-libres
                    }, 1200);
                }
            }
            return;
        }

        this.isSpeakingSentence = true;
        fetch('/api/media/duck?active=true&volume=18').catch(() => {});

        const sentence = this.speechQueue.shift();
        const url = `/api/voice/speak?text=${encodeURIComponent(sentence)}`;
        const audio = new Audio(url);
        this.currentAudio = audio;
        audio.playbackRate = this.voiceRate;

        const onEnd   = () => {
            if (this.currentAudio !== audio) return; // Ignore if audio was replaced or stopped
            this.isSpeakingSentence = false;
            this.currentAudio = null;
            setTimeout(() => this._playNext(), 80);
        };
        audio.onended = onEnd;
        audio.onerror = onEnd;
        audio.play().catch(onEnd);
    }

    stopSpeaking() {
        if (this.activeChatAbortController) {
            try { this.activeChatAbortController.abort(); } catch(e) {}
            this.activeChatAbortController = null;
        }
        if (this.currentAudio) {
            try { this.currentAudio.pause(); } catch(e) {}
            this.currentAudio = null;
        }
        this.speechQueue      = [];
        this.speechBuffer     = '';
        this.isSpeakingSentence = false;
        this.isSpeakingSession  = false;
        fetch('/api/media/duck?active=false').catch(() => {});
    }

    _passivePlaceholder() {
        return this.handsfreeNoWake
            ? '🗣️ Parlez librement à Pixel (Signature vocale active)...'
            : "🎤 Dites « Pixel » pour activer l'écoute...";
    }

    _syncHandsfreeNoWake(enabled) {
        this.handsfreeNoWake = Boolean(enabled);
        const noWakeChk = document.getElementById('speaker-handsfree-nowake');
        if (noWakeChk) noWakeChk.checked = this.handsfreeNoWake;
        if (this.userInput && this.handsfreeEnabled && !this.isWakeActive) {
            this.userInput.placeholder = this._passivePlaceholder();
        }
    }

    _renderSpeakerObservation(obs) {
        const el = document.getElementById('speaker-last-score');
        if (!el || !obs) return;
        const score = Number(obs.speaker_score ?? obs.score ?? 0).toFixed(3);
        const enrolled = obs.speaker_enrolled ?? obs.enrolled;
        const isOwner = obs.is_owner;
        const reason = obs.speaker_reason ?? obs.reason ?? '';
        const textHint = obs.transcript_hint ? ` · « ${obs.transcript_hint} »` : '';
        if (!enrolled) {
            el.textContent = 'Profil non enrôlé — enregistre 5 à 8 phrases (PC + mobile) pour calibrer.';
            el.style.color = '#fbbf24';
            return;
        }
        el.textContent = `Dernier score : ${score} (${isOwner ? 'Voix reconnue ✅' : `Hors seuil — ${reason}`})${textHint}`;
        el.style.color = isOwner ? '#6ee7b7' : '#fca5a5';
    }

    async _setupSpeakerSignatureUI() {
        const badgeEl = document.getElementById('speaker-status-badge');
        const promptEl = document.getElementById('speaker-sample-prompt');
        const enrollBtn = document.getElementById('speaker-enroll-btn');
        const clearBtn = document.getElementById('speaker-clear-btn');
        const threshSlider = document.getElementById('speaker-threshold');
        const threshVal = document.getElementById('speaker-threshold-val');
        const noWakeChk = document.getElementById('speaker-handsfree-nowake');
        const observeChk = document.getElementById('speaker-observe-only');
        if (!badgeEl || !enrollBtn) return;

        const samplePrompts = [
            "Bonjour Pixel, vérifie les actualités et mes messages du matin.",
            "Lance une session de musique ou cherche un mix de 1983.",
            "Rappelle-moi ce que nous avions prévu pour ce week-end.",
            "Quel temps fait-il aujourd'hui et quelle heure est-il ?",
            "Fais une recherche rapide sur le web et résume-moi l'essentiel.",
            "Peux-tu baisser un peu le volume et mettre la suite en attente ?"
        ];
        let promptIdx = 0;

        const updatePrompt = () => {
            if (!promptEl) return;
            promptEl.textContent = `Phrase suggérée : « ${samplePrompts[promptIdx % samplePrompts.length]} »`;
        };

        const refreshStatus = async () => {
            try {
                const res = await fetch('/api/voice/speaker/profile');
                if (!res.ok) {
                    badgeEl.textContent = 'Indisponible';
                    badgeEl.style.color = '#fca5a5';
                    return;
                }
                const st = await res.json();
                if (!st.available) {
                    badgeEl.textContent = 'Worker ONNX arrêté';
                    badgeEl.style.color = '#fca5a5';
                } else {
                    badgeEl.textContent = `Prêt · ${st.sample_count || 0} échantillon(s)`;
                    badgeEl.style.color = st.enrolled ? '#6ee7b7' : '#fbbf24';
                }
                if (threshSlider && typeof st.threshold === 'number') {
                    threshSlider.value = st.threshold.toFixed(2);
                    if (threshVal) threshVal.textContent = st.threshold.toFixed(2);
                }
                if (typeof st.handsfree_no_wake === 'boolean') {
                    this._syncHandsfreeNoWake(st.handsfree_no_wake);
                }
                if (observeChk && typeof st.observe_only === 'boolean') {
                    observeChk.checked = st.observe_only;
                }
                if (st.last_match) {
                    this._renderSpeakerObservation(st.last_match);
                }
            } catch (_) {
                badgeEl.textContent = 'Hors ligne';
            }
        };

        const saveSettings = async (patch) => {
            try {
                const res = await fetch('/api/voice/speaker/profile', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify(patch)
                });
                if (res.ok) await refreshStatus();
            } catch (_) {}
        };

        if (threshSlider) {
            threshSlider.addEventListener('input', () => {
                if (threshVal) threshVal.textContent = parseFloat(threshSlider.value).toFixed(2);
            });
            threshSlider.addEventListener('change', () => {
                saveSettings({ threshold: parseFloat(threshSlider.value) });
            });
        }
        if (noWakeChk) {
            noWakeChk.addEventListener('change', () => {
                this._syncHandsfreeNoWake(noWakeChk.checked);
                saveSettings({
                    handsfree_no_wake: noWakeChk.checked,
                    observe_only: !noWakeChk.checked
                });
            });
        }
        if (observeChk) {
            observeChk.addEventListener('change', () => {
                saveSettings({ observe_only: observeChk.checked });
            });
        }
        if (clearBtn) {
            clearBtn.addEventListener('click', async () => {
                try {
                    const res = await fetch('/api/voice/speaker/profile', { method: 'DELETE' });
                    if (res.ok) {
                        await refreshStatus();
                        if (window.showToast) window.showToast('Profil vocal réinitialisé', 'info');
                    }
                } catch (_) {}
            });
        }

        enrollBtn.addEventListener('click', async () => {
            if (enrollBtn.disabled) return;
            enrollBtn.disabled = true;
            const origLabel = enrollBtn.textContent;
            let stream = null;
            try {
                stream = await navigator.mediaDevices.getUserMedia({ audio: true });
                const chunks = [];
                const recorder = new MediaRecorder(stream);
                recorder.ondataavailable = (e) => {
                    if (e.data && e.data.size > 0) chunks.push(e.data);
                };
                const stopped = new Promise((resolve) => { recorder.onstop = resolve; });
                recorder.start();
                enrollBtn.textContent = '🔴 Parlez maintenant (3,5s)…';
                await new Promise((r) => setTimeout(r, 3500));
                recorder.stop();
                await stopped;

                enrollBtn.textContent = '⏳ Extraction empreinte…';
                const blob = new Blob(chunks, { type: recorder.mimeType || 'audio/webm' });
                const fd = new FormData();
                fd.append('file', blob, 'enroll.webm');
                fd.append('device', /Android|iPhone|iPad/i.test(navigator.userAgent) ? 'web-mobile' : 'web-pc');
                fd.append('phrase', samplePrompts[promptIdx % samplePrompts.length]);

                const res = await fetch('/api/voice/speaker/enroll', { method: 'POST', body: fd });
                if (!res.ok) {
                    const msg = await res.text();
                    if (window.showToast) window.showToast(`Échec enrôlement : ${msg}`, 'error');
                } else {
                    const result = await res.json();
                    promptIdx++;
                    updatePrompt();
                    await refreshStatus();
                    if (window.showToast) {
                        window.showToast(`Échantillon #${result.sample_count} ajouté (cohérence : ${Number(result.consistency_score).toFixed(3)})`, 'success');
                    }
                }
            } catch (err) {
                if (window.showToast) window.showToast(`Micro indisponible : ${err.message || err}`, 'error');
            } finally {
                if (stream) stream.getTracks().forEach((t) => t.stop());
                enrollBtn.disabled = false;
                enrollBtn.textContent = origLabel;
            }
        });

        updatePrompt();
        await refreshStatus();
    }
}

