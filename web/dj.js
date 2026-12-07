(() => {
    const AudioCtx = window.AudioContext || window.webkitAudioContext;
    let ctx = null;
    let masterGain = null;
    let masterLimiter = null;
    let masterOutRouteGain = null;
    let masterAnalyser = null;
    let recDest = null;

    // Master & Headphone PFL (DDJ-FLX4 4-Channel 1-2 / 3-4 + Multi-Card) Audio Routing
    const cueState = {
        masterTarget: localStorage.getItem('pixel_dj_master_sink') || '',
        sinkId: localStorage.getItem('pixel_dj_cue_sink') || '',
        vol: 0.85,
        mix: 0.0, // 0 = 100% PFL, 1 = 100% Master
        cueBus: null,
        cueVolGain: null,
        cuePflSumGain: null,
        cueMasterBlendGain: null,
        cueLocalRouteGain: null,
        splitOutGain: null,
        routingInFlight: false,
        routingQueued: false,
        renderLoopStarted: false,
        routingSnap: null,
        browserOuts: [],
        cueMediaDest: null,
        cueAudioEl: null,
        libAudio: null,
        libGain: null,
        libTrack: null,
        libSeeking: false,
    };

    let libraryTracks = [];
    let selectedLibraryIndex = 0;
    let libraryExpanded = false;
    let activeMasterDeck = 'a';
    let autoDJ = false;
    let queuePanelVisible = false;
    let dualPanelManualPref = true;
    let wideWavesPref = localStorage.getItem('pixel_dj_wide_waves') === '1';
    let autoTransitionInFlight = false;
    let mixInFlight = false;

    // Pixel OpenAudio Continuous Auto-DJ Session State
    const autoSession = {
        active: false,
        starting: false,
        gen: 0,
        fetchEpoch: 0,
        mixNowInFlight: false,
        mixNowCountdownTo: 0,
        mixNowPinned: false,
        queuedPinnedCut: null,
        sessionId: '',
        folderLabel: '',
        nextFetchIdx: 0,
        nextStartCtxTime: 0,
        nextDeckId: 'a',
        segments: [],
        preloaded: {},
        queue: { rendered_max_idx: 0, discoteque: false, tracks: [] },
        imposedPath: '',
        currentSeg: null,
        handoffOutSeg: null,
        entryCrossfade: null,
        lastPreviewPath: '',
        lastReportedPos: -1,
        pendingCueOverrides: {},
        done: false,
    };

    function sleep(ms) {
        return new Promise(resolve => setTimeout(resolve, ms));
    }

    // Equal-power cos/sin curves (0.0 dB sum) for clickless Auto-DJ chunk splices
    const EP_IN_CURVE = new Float32Array(32);
    const EP_OUT_CURVE = new Float32Array(32);
    for (let i = 0; i < 32; i++) {
        const u = i / 31;
        EP_IN_CURVE[i] = Math.sin(u * Math.PI * 0.5);
        EP_OUT_CURVE[i] = Math.cos(u * Math.PI * 0.5);
    }

    // Live Recording State
    let mediaRecorder = null;
    let recChunks = [];
    let recStartMs = 0;
    let recTimerHandle = null;
    let manualTransitionPref = localStorage.getItem('pixel_dj_manual_trans') || 'crossfade';
    let recTracklist = [];

    const cueDragState = {
        active: false,
        marker: null, // 'in' | 'out'
        deckId: null,
        hoveredDeck: null,
        hoveredMarker: null,
        pointerId: null,
        moved: false,
    };

    function getEffectiveIntroSec(deck, dur) {
        if (!deck || !deck.track || !(dur > 0)) return 0;
        const raw = Number(deck.track.intro_trim || 0);
        return Math.max(0, Math.min(Math.max(0, dur - 5.0), Number.isFinite(raw) ? raw : 0));
    }

    function getEffectiveOutroSec(deck, dur) {
        if (!deck || !deck.track || !(dur > 0)) return 0;
        const raw = Number(deck.track.outro_start || 0);
        if (raw > 0) return Math.max(0.5, Math.min(dur, raw));
        if (!deck.autoSeg && dur > 18) return Math.max(5.0, dur - 15.0);
        return 0;
    }

    function syncWideWavesLayout() {
        const stage = document.getElementById('wide-waves-stage');
        const btn = document.getElementById('toggle-wide-waves-btn');
        if (btn) btn.classList.toggle('active', !!wideWavesPref);
        if (!stage) return;
        for (const id of ['a', 'b']) {
            const wrap = document.getElementById(`${id}-wave-wrap`);
            const deckCard = document.getElementById(`deck-${id}`);
            const controls = deckCard ? deckCard.querySelector('.deck-controls-row') : null;
            if (!wrap) continue;
            if (wideWavesPref) {
                stage.appendChild(wrap);
            } else if (deckCard) {
                if (controls) deckCard.insertBefore(wrap, controls);
                else deckCard.appendChild(wrap);
            }
        }
        stage.classList.toggle('hidden', !wideWavesPref);
    }

    const WAVE_ZOOM_STEPS = [1, 2, 4, 8];

    function getWaveViewport(deck, dur) {
        if (!(dur > 0)) return { start: 0, end: 0, span: 0, zoom: 1 };
        const zoom = Math.max(1, Number(deck.waveZoom || 1));
        if (zoom <= 1.01) {
            deck.waveViewStart = 0;
            return { start: 0, end: dur, span: dur, zoom: 1 };
        }
        const span = dur / zoom;
        let start = Number(deck.waveViewStart || 0);
        const cur = getDeckPosition(deck);
        const isDraggingThis = !!(cueDragState.active && cueDragState.deckId === deck.id);
        if (deck.waveFollow && !isDraggingThis) {
            const playingNow = !!(deck.playing || deck.manualPlay || (deck.audio && !deck.audio.paused) || deck.autoSeg);
            if (playingNow) {
                start = cur - span * 0.28;
            } else {
                const effOut = getEffectiveOutroSec(deck, dur);
                const anchor = effOut > 0 ? effOut : cur;
                start = anchor - span * 0.50;
            }
        }
        start = Math.max(0, Math.min(Math.max(0, dur - span), start));
        deck.waveViewStart = start;
        return { start, end: start + span, span, zoom };
    }

    function setDeckWaveZoom(deck, nextZoom, anchorSec = null) {
        if (!deck) return;
        const dur = getDeckDuration(deck);
        const clampedZoom = Math.max(1, Math.min(8, Number(nextZoom || 1)));
        const oldVp = getWaveViewport(deck, dur || 1);
        deck.waveZoom = clampedZoom;
        if (clampedZoom <= 1.01) {
            deck.waveViewStart = 0;
            deck.waveFollow = true;
        } else if (dur > 0 && anchorSec !== null && Number.isFinite(anchorSec)) {
            const newSpan = dur / clampedZoom;
            const rel = oldVp.span > 0 ? Math.max(0, Math.min(1, (anchorSec - oldVp.start) / oldVp.span)) : 0.5;
            deck.waveViewStart = Math.max(0, Math.min(dur - newSpan, anchorSec - rel * newSpan));
        }
        const zoomBtn = document.getElementById(`${deck.id}-zoom-val`);
        if (zoomBtn) zoomBtn.textContent = `×${clampedZoom}`;
        const followBtn = document.getElementById(`${deck.id}-zoom-follow`);
        if (followBtn) followBtn.classList.toggle('active', !!deck.waveFollow);
        const panEl = document.getElementById(`${deck.id}-wave-pan`);
        if (panEl) panEl.classList.toggle('hidden', clampedZoom <= 1.01);
        drawWaveform(deck);
    }

    async function saveTrackCue(track, cues = {}) {
        if (!track || !track.path) return;
        const shortMix = !!(document.getElementById('short-mix-toggle') && document.getElementById('short-mix-toggle').checked);
        const payload = { path: track.path, short_mix: shortMix };
        let changed = false;
        if (typeof cues.intro_trim === 'number' && cues.intro_trim >= 0) {
            const rIn = Math.round(cues.intro_trim * 100) / 100;
            payload.intro_trim = rIn;
            changed = true;
            if (Array.isArray(libraryTracks)) {
                for (const lt of libraryTracks) {
                    if (lt && lt.path === track.path) {
                        lt.intro_trim = rIn;
                        lt.user_cue_in = true;
                        lt.analyzed = true;
                    }
                }
            }
        }
        if (typeof cues.outro_start === 'number' && cues.outro_start > 0) {
            const rOut = Math.round(cues.outro_start * 100) / 100;
            payload.outro_start = rOut;
            changed = true;
            if (Array.isArray(libraryTracks)) {
                for (const lt of libraryTracks) {
                    if (lt && lt.path === track.path) {
                        if (!shortMix) lt.outro_start = rOut;
                        lt.analyzed = true;
                    }
                }
            }
        }
        if (!changed) return;
        renderLibraryRows();
        try {
            await fetch('/api/dj/cue', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify(payload),
            });
        } catch (_) {}
    }

    async function applyAutoNextCueOverride(trackPath, cues = {}) {
        if (!autoSession.active || !autoSession.sessionId || !trackPath) return;
        const curSeg = autoSession.currentSeg;
        const curIdx = curSeg ? curSeg.idx : 0;
        const remActive = (curSeg && ctx) ? Math.max(0, curSeg.endCtxTime - ctx.currentTime) : 0;
        const targetIdx = curIdx + 1;
        const curOv = (autoSession.pendingCueOverrides && autoSession.pendingCueOverrides[trackPath]) || {};
        autoSession.pendingCueOverrides[trackPath] = {
            ...curOv,
            ...(typeof cues.intro_trim === 'number' && cues.intro_trim >= 0 ? { intro_trim: cues.intro_trim } : {}),
            ...(typeof cues.outro_start === 'number' && cues.outro_start > 0 ? { outro_start: cues.outro_start } : {}),
            untilMs: Date.now() + 12000,
        };
        if (remActive <= 18.0) {
            if (remActive >= 4.0 && curSeg && (typeof cues.intro_trim === 'number' || typeof cues.outro_start === 'number')) {
                const curDeck = decks[curSeg.deckId];
                const curOutro = getEffectiveOutroSec(curDeck, curSeg.duration);
                const curPos = getDeckPosition(curDeck);
                const pinnedCut = (curOutro > curPos + 3.5 && curOutro < curSeg.duration - 4.4) ? curOutro : null;
                triggerPixelAutoMixNow(trackPath, pinnedCut, cues.intro_trim, cues.outro_start);
            }
            return;
        }

        invalidatePreloadedFrom(targetIdx);

        const transMode = (document.getElementById('transition-mode') && document.getElementById('transition-mode').value) || 'auto';
        const concierto = !!(document.getElementById('concierto-toggle') && document.getElementById('concierto-toggle').checked);
        const shortMix = !!(document.getElementById('short-mix-toggle') && document.getElementById('short-mix-toggle').checked);
        const body = {
            session_id: autoSession.sessionId,
            current_idx: curIdx,
            track_path: trackPath,
            transition_type: transMode,
            concierto,
            short_mix: shortMix,
        };
        if (typeof cues.intro_trim === 'number' && cues.intro_trim >= 0) body.mix_in_sec = cues.intro_trim;
        if (typeof cues.outro_start === 'number' && cues.outro_start > 0) body.mix_out_sec = cues.outro_start;

        try {
            const res = await fetch('/api/dj/auto_session/queue', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify(body),
            });
            const data = await res.json();
            if (res.ok && data.queue) updateAutoQueue(data.queue);
            autoSession.nextFetchIdx = Math.min(autoSession.nextFetchIdx, targetIdx);
        } catch (_) {}
    }

    function ensureAudioContext() {
        if (ctx) {
            if (ctx.state === 'suspended') ctx.resume();
            return;
        }
        ctx = new AudioCtx();
        masterGain = ctx.createGain();
        masterGain.gain.value = parseFloat(document.getElementById('master-vol').value || '0.95');

        // Transparent safety brickwall limiter on Master to prevent DAC clipping on 100%+100% mixes
        masterLimiter = ctx.createDynamicsCompressor();
        masterLimiter.threshold.value = -1.5;
        masterLimiter.knee.value = 3.0;
        masterLimiter.ratio.value = 16.0;
        masterLimiter.attack.value = 0.002;
        masterLimiter.release.value = 0.08;

        masterAnalyser = ctx.createAnalyser();
        masterAnalyser.fftSize = 256;

        masterOutRouteGain = ctx.createGain();
        masterOutRouteGain.gain.value = 1.0;

        recDest = ctx.createMediaStreamDestination();
        masterGain.connect(masterLimiter);
        masterLimiter.connect(masterAnalyser);
        masterAnalyser.connect(masterOutRouteGain);
        masterOutRouteGain.connect(ctx.destination);
        masterLimiter.connect(recDest);

        // Headphone Cue (PFL) & Split Mono Graph
        cueState.cueBus = ctx.createGain();
        cueState.cuePflSumGain = ctx.createGain();
        cueState.cueMasterBlendGain = ctx.createGain();
        cueState.cueVolGain = ctx.createGain();
        cueState.cueVolGain.gain.value = cueState.vol;
        cueState.cueLocalRouteGain = ctx.createGain();
        cueState.cueLocalRouteGain.gain.value = 0.0;
        cueState.splitOutGain = ctx.createGain();
        cueState.splitOutGain.gain.value = 0.0;

        cueState.cuePflSumGain.connect(cueState.cueBus);
        cueState.cueMasterBlendGain.connect(cueState.cueBus);
        masterLimiter.connect(cueState.cueMasterBlendGain);
        cueState.cueBus.connect(cueState.cueVolGain);

        cueState.cueMediaDest = ctx.createMediaStreamDestination();
        cueState.cueVolGain.connect(cueState.cueMediaDest);
        cueState.cueVolGain.connect(cueState.cueLocalRouteGain);
        cueState.cueLocalRouteGain.connect(ctx.destination);

        // Split Mono Merger: Ch 0 (Left) = Cue PFL, Ch 1 (Right) = Master Mix
        const splitMerger = ctx.createChannelMerger(2);
        const cueMono = ctx.createGain();
        cueMono.channelCount = 1;
        cueMono.channelCountMode = 'explicit';
        const masterMono = ctx.createGain();
        masterMono.channelCount = 1;
        masterMono.channelCountMode = 'explicit';
        cueState.cueVolGain.connect(cueMono);
        masterLimiter.connect(masterMono);
        cueMono.connect(splitMerger, 0, 0);
        masterMono.connect(splitMerger, 0, 1);
        splitMerger.connect(cueState.splitOutGain);
        cueState.splitOutGain.connect(ctx.destination);

        cueState.cueAudioEl = new Audio();
        cueState.cueAudioEl.srcObject = cueState.cueMediaDest.stream;
        cueState.cueAudioEl.muted = true;

        // Independent Library Pre-listen Stream
        cueState.libAudio = new Audio();
        cueState.libAudio.crossOrigin = 'anonymous';
        cueState.libAudio.preload = 'auto';
        const libSrc = ctx.createMediaElementSource(cueState.libAudio);
        cueState.libGain = ctx.createGain();
        cueState.libGain.gain.value = 1.0;
        libSrc.connect(cueState.libGain);
        cueState.libGain.connect(cueState.cueBus);
        cueState.libAudio.addEventListener('ended', () => stopLibraryPrelisten());

        initDeckAudio(decks.a);
        initDeckAudio(decks.b);
        const initXfEl = document.getElementById('crossfader');
        updateCrossfaderGain(initXfEl ? initXfEl.value : '0');
        applyCueRouting();
        if (!cueState.renderLoopStarted) {
            cueState.renderLoopStarted = true;
            requestAnimationFrame(renderLoop);
        }
    }

    function createDeckState(id) {
        return {
            id,
            track: null,
            peaks: [],
            audio: new Audio(),
            audioBuffer: null,
            loudness: null,
            scrollData: null,
            gridCache: null,
            decodePromise: null,
            manualPlay: null,
            manualOffset: 0,
            playbackRate: 1.0,
            syncLockMsg: '',
            syncLockUntil: 0,
            playing: false,
            downloading: false,
            pflActive: false,
            loopActive: false,
            loopStart: 0,
            loopEnd: 0,
            loopInPending: false,
            beatLoopSize: null,
            hotcues: new Array(8).fill(null),
            cuePointSec: null,
            cfxValue: 0,
            chVolume: 1.0,
            tempoRange: 0.16,
            fxActive: { jet_flanger: false, echo_out: false, filter_sweep: false, vinyl_brake: false },
            vinylCancel: null,
            nodes: null,
            autoQueued: false,
            waveZoom: 1,
            waveViewStart: 0,
            waveFollow: true,
        };
    }

    const decks = {
        a: createDeckState('a'),
        b: createDeckState('b'),
    };
    decks.a.audio.crossOrigin = 'anonymous';
    decks.b.audio.crossOrigin = 'anonymous';
    decks.a.audio.preload = 'auto';
    decks.b.audio.preload = 'auto';

    function initDeckAudio(deck) {
        if (deck.nodes || !ctx) return;
        const src = ctx.createMediaElementSource(deck.audio);
        const inputNormGain = ctx.createGain();
        inputNormGain.gain.value = 1.0;

        const eqLow = ctx.createBiquadFilter();
        eqLow.type = 'lowshelf';
        eqLow.frequency.value = 210;

        const eqMid = ctx.createBiquadFilter();
        eqMid.type = 'peaking';
        eqMid.frequency.value = 1100;
        eqMid.Q.value = 0.9;

        const eqHigh = ctx.createBiquadFilter();
        eqHigh.type = 'highshelf';
        eqHigh.frequency.value = 3400;

        const sweepFilter = ctx.createBiquadFilter();
        sweepFilter.type = 'highpass';
        sweepFilter.frequency.value = 20;
        sweepFilter.Q.value = 1.4;

        // Jet Flanger chain (modulated delay + feedback)
        const flDelay = ctx.createDelay(0.05);
        flDelay.delayTime.value = 0.0022;
        const flFb = ctx.createGain();
        flFb.gain.value = 0.0;
        const flWet = ctx.createGain();
        flWet.gain.value = 0.0;
        const flLfo = ctx.createOscillator();
        flLfo.type = 'sine';
        flLfo.frequency.value = 0.5;
        const flLfoGain = ctx.createGain();
        flLfoGain.gain.value = 0.0018;
        flLfo.connect(flLfoGain);
        flLfoGain.connect(flDelay.delayTime);
        flLfo.start();

        // BPM Echo Out chain (delay + BBD 3.2kHz lowpass + feedback, routed post-xfader to master)
        const echoSend = ctx.createGain();
        echoSend.gain.value = 0.0;
        const echoDelay = ctx.createDelay(2.0);
        echoDelay.delayTime.value = 0.25;
        const echoLp = ctx.createBiquadFilter();
        echoLp.type = 'lowpass';
        echoLp.frequency.value = 3200;
        const echoFb = ctx.createGain();
        echoFb.gain.value = 0.0;
        const echoWet = ctx.createGain();
        echoWet.gain.value = 0.0;
        const echoChannelGain = ctx.createGain();
        echoChannelGain.gain.value = 1.0;
        const echoMasterBypass = ctx.createGain();
        echoMasterBypass.gain.value = 0.0;

        const trimGain = ctx.createGain();
        trimGain.gain.value = parseFloat(document.getElementById(`${deck.id}-gain`).value || '1.0');

        const chVolEl = document.getElementById(`${deck.id}-vol`);
        const chFaderGain = ctx.createGain();
        chFaderGain.gain.value = parseFloat((chVolEl && chVolEl.value) || '1.0');

        const deckAnalyser = ctx.createAnalyser();
        deckAnalyser.fftSize = 128;
        deckAnalyser.smoothingTimeConstant = 0.6;

        const xfGain = ctx.createGain();
        const xfElInit = document.getElementById('crossfader');
        const initGains = computeCrossfaderGains(xfElInit ? xfElInit.value : '0');
        xfGain.gain.value = deck.id === 'a' ? initGains.gainA : initGains.gainB;

        // Pre-Fader Listen (PFL) tap before channel fader & crossfader
        const pflGain = ctx.createGain();
        pflGain.gain.value = 0.0;

        src.connect(inputNormGain);
        inputNormGain.connect(eqLow);
        eqLow.connect(eqMid);
        eqMid.connect(eqHigh);
        eqHigh.connect(sweepFilter);

        // Dry path
        sweepFilter.connect(trimGain);

        // Flanger parallel wet path
        sweepFilter.connect(flDelay);
        flDelay.connect(flFb);
        flFb.connect(flDelay);
        flDelay.connect(flWet);
        flWet.connect(trimGain);

        // Echo routed cleanly inside Deck channel (trimGain -> chFaderGain -> xfGain & PFL); bypass used only on Mix-Now post-fader modes
        sweepFilter.connect(echoSend);
        echoSend.connect(echoDelay);
        echoDelay.connect(echoLp);
        echoLp.connect(echoFb);
        echoFb.connect(echoDelay);
        echoLp.connect(echoWet);
        echoWet.connect(echoChannelGain);
        echoChannelGain.connect(trimGain);
        echoWet.connect(echoMasterBypass);
        echoMasterBypass.connect(masterGain);

        trimGain.connect(deckAnalyser);
        trimGain.connect(chFaderGain);
        chFaderGain.connect(xfGain);
        xfGain.connect(masterGain);
        if (cueState.cuePflSumGain) {
            trimGain.connect(pflGain);
            pflGain.connect(cueState.cuePflSumGain);
        }

        deck.nodes = {
            inputNormGain, eqLow, eqMid, eqHigh, sweepFilter,
            flDelay, flFb, flWet, flLfo,
            echoSend, echoDelay, echoFb, echoWet, echoChannelGain, echoMasterBypass,
            trimGain, chFaderGain, deckAnalyser, xfGain, pflGain,
        };
    }

    function setDeckChannelVolume(id, rawVal) {
        ensureAudioContext();
        const deck = decks[id];
        if (!deck) return;
        const v = Math.max(0, Math.min(1, Number(rawVal)));
        deck.chVolume = Number.isFinite(v) ? v : 1.0;
        const el = document.getElementById(`${id}-vol`);
        if (el) el.value = deck.chVolume.toFixed(2);
        if (deck.nodes && deck.nodes.chFaderGain && ctx) {
            deck.nodes.chFaderGain.gain.setTargetAtTime(deck.chVolume, ctx.currentTime, 0.015);
        }
    }

    function setDeckCFX(id, rawNorm, smartCfxActive = false) {
        ensureAudioContext();
        const deck = decks[id];
        if (!deck) return;
        let norm = Math.max(-1, Math.min(1, Number(rawNorm) || 0));
        if (Math.abs(norm) < 0.045) norm = 0;
        deck.cfxValue = norm;
        const el = document.getElementById(`${id}-cfx`);
        if (el) el.value = norm.toFixed(2);
        if (!deck.nodes || !ctx) return;

        const now = ctx.currentTime;
        const sf = deck.nodes.sweepFilter;
        if (norm === 0) {
            if (!deck.fxActive.filter_sweep) {
                sf.type = 'highpass';
                sf.frequency.setTargetAtTime(20, now, 0.025);
                sf.Q.setTargetAtTime(0.707, now, 0.025);
            }
            if (smartCfxActive && !deck.fxActive.jet_flanger) {
                deck.nodes.flFb.gain.setTargetAtTime(0.0, now, 0.04);
                deck.nodes.flWet.gain.setTargetAtTime(0.0, now, 0.04);
            }
        } else if (norm < 0) {
            // Sound Color FX Left: Warm Resonant Low-Pass (18 kHz -> 130 Hz)
            const u = Math.abs(norm);
            const freq = 18000 * Math.pow(130 / 18000, u);
            if (sf.type !== 'lowpass') sf.type = 'lowpass';
            sf.frequency.setTargetAtTime(freq, now, 0.02);
            sf.Q.setTargetAtTime(1.75, now, 0.02);
        } else {
            // Sound Color FX Right: Crisp Resonant High-Pass (25 Hz -> 6.5 kHz)
            const freq = 25 * Math.pow(6500 / 25, norm);
            if (sf.type !== 'highpass') sf.type = 'highpass';
            sf.frequency.setTargetAtTime(freq, now, 0.02);
            sf.Q.setTargetAtTime(1.75, now, 0.02);
        }

        if (smartCfxActive && norm !== 0 && !deck.fxActive.jet_flanger) {
            const amt = Math.min(1, Math.abs(norm));
            const bpm = deck.track && deck.track.bpm ? deck.track.bpm * getDeckRate(deck) : 120;
            const beatSec = 60.0 / Math.max(70, bpm);
            deck.nodes.flLfo.frequency.setValueAtTime(1.0 / (4.0 * beatSec), now);
            deck.nodes.flFb.gain.setTargetAtTime(0.55 * amt, now, 0.03);
            deck.nodes.flWet.gain.setTargetAtTime(0.45 * amt, now, 0.03);
        }
    }

    function measureBufferLoudness(buf) {
        if (!buf || buf.length < 4096) return { rmsDb: -14.0, peakDb: -1.0, peak: 0.89 };
        const ch0 = buf.getChannelData(0);
        const ch1 = buf.numberOfChannels > 1 ? buf.getChannelData(1) : ch0;
        const step = Math.max(1, Math.floor(buf.length / 260000));
        const blockSize = 4096;
        const blockEnergies = [];
        let globalPeak = 0;
        let sumSq = 0;
        let count = 0;
        for (let i = 0; i < buf.length; i += step) {
            const a0 = Math.abs(ch0[i]);
            const a1 = Math.abs(ch1[i]);
            if (a0 > globalPeak) globalPeak = a0;
            if (a1 > globalPeak) globalPeak = a1;
            sumSq += 0.5 * (ch0[i] * ch0[i] + ch1[i] * ch1[i]);
            count += 1;
            if (count >= blockSize) {
                const m = sumSq / count;
                if (m > 1e-6) blockEnergies.push(m);
                sumSq = 0;
                count = 0;
            }
        }
        if (count > 256) {
            const m = sumSq / count;
            if (m > 1e-6) blockEnergies.push(m);
        }
        if (!blockEnergies.length) {
            return {
                rmsDb: -14.0,
                peakDb: 20 * Math.log10(Math.max(1e-4, globalPeak)),
                peak: Math.max(1e-4, globalPeak),
            };
        }
        // Average upper 70% active energy blocks so quiet intros never over-boost loud drops
        blockEnergies.sort((a, b) => a - b);
        const startIdx = Math.floor(blockEnergies.length * 0.30);
        let gatedSum = 0;
        for (let j = startIdx; j < blockEnergies.length; j++) gatedSum += blockEnergies[j];
        const rms = Math.sqrt(gatedSum / Math.max(1, blockEnergies.length - startIdx));
        return {
            rmsDb: 20 * Math.log10(Math.max(1e-5, rms)),
            peakDb: 20 * Math.log10(Math.max(1e-4, globalPeak)),
            peak: Math.max(1e-4, globalPeak),
        };
    }

    function getInputNormTargetDb() {
        const el = document.getElementById('input-norm-select');
        const v = el ? el.value : (localStorage.getItem('pixel_dj_input_norm') || '-14');
        if (v === 'off') return null;
        const parsed = parseFloat(v);
        return Number.isFinite(parsed) ? parsed : -14.0;
    }

    function computeDeckInputNormGain(deck) {
        const targetDb = getInputNormTargetDb();
        if (targetDb === null) return { gain: 1.0, db: 0.0, active: false };
        const isAutoAudio = !!(deck.autoSeg || (autoSession.handoffOutSeg && autoSession.handoffOutSeg.deckId === deck.id));
        if (isAutoAudio) {
            // OpenAudio chunks are already normalized to -14.0 LUFS
            const diffDb = Math.max(-12.0, Math.min(4.0, targetDb - (-14.0)));
            return { gain: Math.pow(10, diffDb / 20), db: diffDb, active: true };
        }
        if (deck.loudness) {
            let diffDb = targetDb - deck.loudness.rmsDb;
            const maxSafeBoostDb = (-1.0) - deck.loudness.peakDb; // keep true peak <= -1.0 dBFS
            diffDb = Math.min(diffDb, maxSafeBoostDb);
            diffDb = Math.max(-16.0, Math.min(9.0, diffDb));
            return { gain: Math.pow(10, diffDb / 20), db: diffDb, active: true };
        }
        if (deck.track && deck.track.rms_db && deck.track.rms_db < -1 && deck.track.rms_db > -60) {
            const diffDb = Math.max(-15.0, Math.min(6.0, targetDb - deck.track.rms_db));
            return { gain: Math.pow(10, diffDb / 20), db: diffDb, active: true };
        }
        return { gain: 1.0, db: 0.0, active: true };
    }

    function applyDeckInputNorm(id) {
        const deck = decks[id];
        if (!deck) return;
        const res = computeDeckInputNormGain(deck);
        if (deck.nodes && deck.nodes.inputNormGain && ctx) {
            deck.nodes.inputNormGain.gain.setTargetAtTime(res.gain, ctx.currentTime, 0.025);
        }
        const badge = document.getElementById(`${id}-norm`);
        if (badge) {
            badge.classList.remove('cut', 'boost');
            if (!res.active) {
                badge.textContent = 'NORM OFF';
            } else if (!deck.track) {
                badge.textContent = `${getInputNormTargetDb()} dB`;
            } else {
                const sign = res.db >= 0 ? '+' : '';
                badge.textContent = `${sign}${res.db.toFixed(1)} dB`;
                if (res.db <= -0.8) badge.classList.add('cut');
                else if (res.db >= 0.8) badge.classList.add('boost');
            }
        }
    }

    function applyAllInputNorm() {
        applyDeckInputNorm('a');
        applyDeckInputNorm('b');
        if (cueState.libTrack && cueState.libGain && ctx) {
            const tDb = getInputNormTargetDb();
            let g = 1.0;
            if (tDb !== null && cueState.libTrack.rms_db && cueState.libTrack.rms_db < -1 && cueState.libTrack.rms_db > -60) {
                const diff = Math.max(-15.0, Math.min(4.0, tDb - cueState.libTrack.rms_db));
                g = Math.pow(10, diff / 20);
            }
            cueState.libGain.gain.setTargetAtTime(g, ctx.currentTime, 0.025);
        }
    }

    function fmtTime(sec) {
        if (!Number.isFinite(sec) || sec < 0) sec = 0;
        const m = Math.floor(sec / 60);
        const s = Math.floor(sec % 60);
        return `${String(m).padStart(2, '0')}:${String(s).padStart(2, '0')}`;
    }

    function camelotDistance(c1, c2) {
        if (!c1 || !c2) return 99;
        if (c1 === c2) return 0;
        const m1 = /^(\d+)([AB])$/i.exec(c1);
        const m2 = /^(\d+)([AB])$/i.exec(c2);
        if (!m1 || !m2) return 99;
        const n1 = parseInt(m1[1], 10), s1 = m1[2].toUpperCase();
        const n2 = parseInt(m2[1], 10), s2 = m2[2].toUpperCase();
        if (n1 === n2 && s1 !== s2) return 1;
        const diff = Math.min(Math.abs(n1 - n2), 12 - Math.abs(n1 - n2));
        if (s1 === s2 && diff <= 1) return 1;
        return diff + (s1 === s2 ? 0 : 1);
    }

    function computeCrossfaderGains(val) {
        const x = Math.max(0, Math.min(1, parseFloat(val) || 0));
        const curveEl = document.getElementById('xf-curve');
        const curve = curveEl ? curveEl.value : 'power';
        let gainA = Math.cos(x * Math.PI * 0.5);
        let gainB = Math.sin(x * Math.PI * 0.5);
        if (curve === 'full') {
            gainA = x <= 0.5 ? 1.0 : Math.max(0.0, (1.0 - x) * 2.0);
            gainB = x >= 0.5 ? 1.0 : Math.max(0.0, x * 2.0);
        } else if (curve === 'linear') {
            gainA = 1.0 - x;
            gainB = x;
        } else if (curve === 'cut') {
            gainA = x <= 0.12 ? 1.0 : (x >= 0.88 ? 0.0 : Math.cos(((x - 0.12) / 0.76) * Math.PI * 0.5));
            gainB = x >= 0.88 ? 1.0 : (x <= 0.12 ? 0.0 : Math.sin(((x - 0.12) / 0.76) * Math.PI * 0.5));
        }
        return { gainA, gainB };
    }

    function updateCrossfaderGain(val) {
        const { gainA, gainB } = computeCrossfaderGains(val);
        const pctA = Math.round(gainA * 100);
        const pctB = Math.round(gainB * 100);
        const readout = document.getElementById('xf-level-readout');
        if (readout) readout.textContent = `A ${pctA}% · B ${pctB}%`;
        if (decks.a.nodes && ctx) decks.a.nodes.xfGain.gain.setTargetAtTime(gainA, ctx.currentTime, 0.015);
        if (decks.b.nodes && ctx) decks.b.nodes.xfGain.gain.setTargetAtTime(gainB, ctx.currentTime, 0.015);
        updateCueDeckGains(gainA, gainB);
    }

    function updateCueDeckGains(gainAOverride = null, gainBOverride = null) {
        if (!ctx) return;
        const now = ctx.currentTime;
        const separateSink = !!(
            cueState.sinkId &&
            cueState.sinkId !== '' &&
            isAudioTargetAvailable(cueState.sinkId, cueState.routingSnap)
        );
        const x = (document.getElementById('crossfader') && document.getElementById('crossfader').value) || '0';
        const computed = (gainAOverride === null || gainBOverride === null) ? computeCrossfaderGains(x) : null;
        const xfGainMap = {
            a: gainAOverride !== null ? gainAOverride : computed.gainA,
            b: gainBOverride !== null ? gainBOverride : computed.gainB,
        };
        let anyLocalCue = !!(cueState.libTrack);
        for (const id of ['a', 'b']) {
            const d = decks[id];
            if (!d.nodes || !d.nodes.pflGain) continue;
            // Avoid comb-filtering on single shared device when that deck is already audible on Master
            const g = d.pflActive ? (separateSink || xfGainMap[id] < 0.25 ? 1.0 : 0.0) : 0.0;
            d.nodes.pflGain.gain.setTargetAtTime(g, now, 0.015);
            if (g > 0.01) anyLocalCue = true;
        }
        if (cueState.cuePflSumGain) {
            const pflLevel = separateSink ? Math.max(0.0, 1.0 - Math.max(0, (cueState.mix - 0.5) * 2.0)) : 1.0;
            cueState.cuePflSumGain.gain.setTargetAtTime(pflLevel, now, 0.02);
        }
        if (cueState.cueMasterBlendGain) {
            const masterBlend = separateSink ? Math.min(1.0, cueState.mix * 2.0) : 0.0;
            cueState.cueMasterBlendGain.gain.setTargetAtTime(masterBlend, now, 0.02);
        }
        if (cueState.cueLocalRouteGain) {
            const useLocal = !separateSink && anyLocalCue;
            cueState.cueLocalRouteGain.gain.setTargetAtTime(useLocal ? 1.0 : 0.0, now, 0.02);
        }
    }

    function findBrowserSinkDeviceId(targetChoice) {
        if (!targetChoice || !Array.isArray(cueState.browserOuts)) return '';
        const exact = cueState.browserOuts.find(d => d.deviceId === targetChoice);
        if (exact) return exact.deviceId;
        if (targetChoice === 'flx4_ch34') {
            const m = cueState.browserOuts.find(d => /DDJ-FLX4_Ecouteurs_Canaux_3-4|FLX4.*Canaux 3/i.test(d.label || ''));
            return m ? m.deviceId : '';
        }
        if (targetChoice === 'flx4_ch12') {
            const m = cueState.browserOuts.find(d => /DDJ-FLX4_Master_Canaux_1-2|FLX4.*Canaux 1/i.test(d.label || ''));
            return m ? m.deviceId : '';
        }
        if (targetChoice === 'mk2_ch34') {
            const m = cueState.browserOuts.find(d => /Inpulse200Mk2_Ecouteurs_Canaux_3-4/i.test(d.label || ''));
            return m ? m.deviceId : '';
        }
        if (targetChoice === 'mk2_ch12') {
            const m = cueState.browserOuts.find(d => /Inpulse200Mk2_Master_Canaux_1-2/i.test(d.label || ''));
            return m ? m.deviceId : '';
        }
        // Match by PipeWire sink description from backend snapshot
        if (cueState.routingSnap && Array.isArray(cueState.routingSnap.master_options)) {
            const opt = cueState.routingSnap.master_options.find(o => o.id === targetChoice);
            if (opt && opt.label) {
                const clean = opt.label.replace(/^[^\w]+/, '').trim().toLowerCase();
                const m = cueState.browserOuts.find(d => clean && (d.label || '').toLowerCase().includes(clean));
                if (m) return m.deviceId;
            }
        }
        return '';
    }

    function isAudioTargetAvailable(targetChoice, snap) {
        if (!targetChoice || targetChoice === '__default__' || targetChoice === '__split__') return true;
        if (targetChoice === 'flx4_ch12' || targetChoice === 'flx4_ch34') {
            return !!(snap && snap.flx4_found);
        }
        if (targetChoice === 'mk2_ch12' || targetChoice === 'mk2_ch34') {
            return !!(snap && snap.mk2_found);
        }
        if (snap && Array.isArray(snap.master_options) && snap.master_options.some(o => o.id === targetChoice)) {
            return true;
        }
        if (snap && Array.isArray(snap.cue_options) && snap.cue_options.some(o => o.id === targetChoice)) {
            return true;
        }
        return Array.isArray(cueState.browserOuts) && cueState.browserOuts.some(d => d.deviceId === targetChoice);
    }

    async function postBackendAudioRouting(masterChoice, cueChoice, usedSetSinkID = false, save = false) {
        try {
            const masterSel = document.getElementById('master-sink-select');
            const cueSel = document.getElementById('cue-sink-select');
            const masterLabel = (masterSel && masterSel.selectedOptions[0])
                ? masterSel.selectedOptions[0].textContent.replace(/\s*\(débranchée\)$/i, '').trim()
                : '';
            const cueLabel = (cueSel && cueSel.selectedOptions[0])
                ? cueSel.selectedOptions[0].textContent.replace(/\s*\(débranchée\)$/i, '').trim()
                : '';
            const res = await fetch('/api/dj/audio/routing', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({
                    master: masterChoice || '__default__',
                    master_label: masterLabel,
                    cue: cueChoice || '',
                    cue_label: cueLabel,
                    cue_vol: cueState.vol,
                    cue_mix: cueState.mix,
                    used_set_sink_id: !!usedSetSinkID,
                    save: !!save,
                }),
            });
            if (res.ok) {
                cueState.routingSnap = await res.json();
                return cueState.routingSnap;
            }
        } catch (_) {}
        return null;
    }

    async function unlockBrowserAudioDeviceLabels() {
        if (!navigator.mediaDevices || !navigator.mediaDevices.getUserMedia) return;
        const alreadyNamed = Array.isArray(cueState.browserOuts) && cueState.browserOuts.some(d => !!(d.label && d.label.trim()));
        if (alreadyNamed) return;
        try {
            const tmp = await navigator.mediaDevices.getUserMedia({ audio: true });
            tmp.getTracks().forEach(t => t.stop());
            const devices = await navigator.mediaDevices.enumerateDevices();
            cueState.browserOuts = devices.filter(d => d.kind === 'audiooutput' && d.deviceId !== 'default');
        } catch (_) {}
    }

    async function applyCueRouting(saveConfig = false) {
        if (cueState.routingInFlight) {
            cueState.routingQueued = true;
            if (saveConfig) cueState.routingQueuedSave = true;
            return;
        }
        cueState.routingInFlight = true;
        try {
            const hintEl = document.getElementById('cue-status-hint');
            const masterTarget = cueState.masterTarget || '__default__';
            const sinkId = cueState.sinkId || '';

            // 1. Ensure PipeWire virtual sinks (Canaux 1-2 & Canaux 3-4) exist & optionally persist config on server
            const snap = await postBackendAudioRouting(masterTarget, sinkId, true, !!saveConfig) || cueState.routingSnap;
            const masterAvailable = isAudioTargetAvailable(masterTarget, snap);
            const cueAvailable = sinkId ? isAudioTargetAvailable(sinkId, snap) : false;

            if (ctx && masterOutRouteGain && cueState.splitOutGain && cueState.cueVolGain) {
                const now = ctx.currentTime;
                cueState.cueVolGain.gain.setTargetAtTime(cueState.vol, now, 0.02);

                let masterBoundViaSinkId = false;
                if (typeof ctx.setSinkId === 'function') {
                    const mDevId = masterAvailable ? findBrowserSinkDeviceId(masterTarget) : '';
                    if (mDevId) {
                        try {
                            await ctx.setSinkId(mDevId);
                            masterBoundViaSinkId = true;
                        } catch (_) {}
                    } else if (masterTarget === '__default__' || !masterAvailable) {
                        try { await ctx.setSinkId(''); } catch (_) {}
                    }
                }

                if (sinkId === '__split__') {
                    masterOutRouteGain.gain.setTargetAtTime(0.0, now, 0.02);
                    cueState.splitOutGain.gain.setTargetAtTime(1.0, now, 0.02);
                    if (cueState.cueAudioEl) {
                        cueState.cueAudioEl.muted = true;
                        cueState.cueAudioEl.pause();
                    }
                    if (!masterBoundViaSinkId && masterAvailable) {
                        await postBackendAudioRouting(masterTarget, '', false, false);
                    }
                    if (hintEl) hintEl.textContent = '🔀 Mode Split : Oreille G = Casque · Oreille D = Public';
                } else if (sinkId && cueAvailable) {
                    masterOutRouteGain.gain.setTargetAtTime(1.0, now, 0.02);
                    cueState.splitOutGain.gain.setTargetAtTime(0.0, now, 0.02);
                    let cueBoundViaSinkId = false;
                    if (cueState.cueAudioEl) {
                        const matchedCueDevId = findBrowserSinkDeviceId(sinkId);
                        if (matchedCueDevId && typeof cueState.cueAudioEl.setSinkId === 'function') {
                            try {
                                await cueState.cueAudioEl.setSinkId(matchedCueDevId);
                                cueBoundViaSinkId = true;
                            } catch (_) {}
                        }
                        cueState.cueAudioEl.muted = false;
                        await cueState.cueAudioEl.play().catch(() => {});
                    }

                    // If browser device labels weren't unlocked yet, PipeWire backend pins Master (1-2) & Écouteurs (3-4) streams directly!
                    if ((!masterBoundViaSinkId && masterAvailable) || !cueBoundViaSinkId) {
                        setTimeout(() => postBackendAudioRouting(masterTarget, sinkId, false, false), 90);
                    }

                    if (hintEl) {
                        if (masterTarget === 'flx4_ch12' && sinkId === 'flx4_ch34') {
                            hintEl.textContent = '✅ FLX4 : Master → Canaux 1-2 · Écouteurs → Canaux 3-4';
                        } else if (masterTarget === 'mk2_ch12' && sinkId === 'mk2_ch34') {
                            hintEl.textContent = '✅ Inpulse Mk2 : Master → Canaux 1-2 · Écouteurs → Canaux 3-4';
                        } else {
                            const cueSel = document.getElementById('cue-sink-select');
                            const cueLabel = (cueSel && cueSel.selectedOptions[0]) ? cueSel.selectedOptions[0].textContent : 'Écouteurs';
                            hintEl.textContent = `🎧 Isolée → ${cueLabel}`;
                        }
                    }
                } else {
                    masterOutRouteGain.gain.setTargetAtTime(1.0, now, 0.02);
                    cueState.splitOutGain.gain.setTargetAtTime(0.0, now, 0.02);
                    if (cueState.cueAudioEl) {
                        cueState.cueAudioEl.muted = true;
                        cueState.cueAudioEl.pause();
                    }
                    if (!masterBoundViaSinkId && masterAvailable) {
                        await postBackendAudioRouting(masterTarget, '', false, false);
                    }
                    if (hintEl) {
                        if ((masterTarget === 'flx4_ch12' || sinkId === 'flx4_ch34') && !(snap && snap.flx4_found)) {
                            hintEl.textContent = '🎛 Config FLX4 1-2 / 3-4 mémorisée (débranchée) — sortie PC active';
                        } else if ((masterTarget === 'mk2_ch12' || sinkId === 'mk2_ch34') && !(snap && snap.mk2_found)) {
                            hintEl.textContent = '🎛 Config Inpulse Mk2 mémorisée (débranchée) — sortie PC active';
                        } else if (!masterAvailable || (sinkId && !cueAvailable)) {
                            hintEl.textContent = '🔌 Carte son mémorisée débranchée — sortie PC active en attendant';
                        } else {
                            hintEl.textContent = '🎧 Sortie partagée (clique 🎛 FLX4 1-2 / 3-4 pour isoler)';
                        }
                    }
                }
            }
            updateCueDeckGains();
        } finally {
            cueState.routingInFlight = false;
            if (cueState.routingQueued) {
                const nextSave = !!cueState.routingQueuedSave;
                cueState.routingQueued = false;
                cueState.routingQueuedSave = false;
                applyCueRouting(nextSave);
            }
        }
    }

    async function refreshAudioOutputDevices() {
        const masterSel = document.getElementById('master-sink-select');
        const cueSel = document.getElementById('cue-sink-select');
        if (!cueSel) return;

        let snap = null;
        try {
            const r = await fetch('/api/dj/audio/routing');
            if (r.ok) {
                snap = await r.json();
                cueState.routingSnap = snap;
            }
        } catch (_) {}

        if (navigator.mediaDevices && navigator.mediaDevices.enumerateDevices) {
            try {
                const devices = await navigator.mediaDevices.enumerateDevices();
                cueState.browserOuts = devices.filter(d => d.kind === 'audiooutput' && d.deviceId !== 'default');
            } catch (_) {
                cueState.browserOuts = [];
            }
        }

        const flx4Found = !!(snap && snap.flx4_found);
        const mk2Found = !!(snap && snap.mk2_found);
        const savedCfg = (snap && snap.saved_config) || null;
        const localConfigured = localStorage.getItem('pixel_dj_audio_configured') === '1';

        // Hydrate from server-side persisted sound card config when localStorage is empty (e.g. new browser/profile/port)
        if (!localConfigured && savedCfg && savedCfg.configured) {
            cueState.masterTarget = savedCfg.master || '__default__';
            cueState.sinkId = savedCfg.cue || '';
            if (typeof savedCfg.cue_vol === 'number' && savedCfg.cue_vol > 0) {
                cueState.vol = savedCfg.cue_vol;
                const cueVolEl = document.getElementById('cue-vol');
                const cueVolLbl = document.getElementById('cue-vol-val');
                if (cueVolEl) cueVolEl.value = String(cueState.vol);
                if (cueVolLbl) cueVolLbl.textContent = `${Math.round(cueState.vol * 100)}%`;
            }
            if (typeof savedCfg.cue_mix === 'number' && savedCfg.cue_mix >= 0) {
                cueState.mix = savedCfg.cue_mix;
                const cueMixEl = document.getElementById('cue-mix');
                const cueMixLbl = document.getElementById('cue-mix-val');
                if (cueMixEl) cueMixEl.value = String(cueState.mix);
                if (cueMixLbl) {
                    const mPct = Math.round(cueState.mix * 100);
                    cueMixLbl.textContent = mPct <= 2 ? '100% PFL' : (mPct >= 98 ? '100% MASTER' : `${100 - mPct}/${mPct}`);
                }
            }
            localStorage.setItem('pixel_dj_master_sink', cueState.masterTarget);
            localStorage.setItem('pixel_dj_cue_sink', cueState.sinkId);
            localStorage.setItem('pixel_dj_audio_configured', '1');
        }

        const alreadyConfigured = localStorage.getItem('pixel_dj_audio_configured') === '1' || !!(savedCfg && savedCfg.configured);

        // Auto-select DDJ-FLX4 1-2 Master + 3-4 Écouteurs on first detection so it works out of the box!
        if (flx4Found && !alreadyConfigured) {
            cueState.masterTarget = 'flx4_ch12';
            cueState.sinkId = 'flx4_ch34';
            localStorage.setItem('pixel_dj_master_sink', 'flx4_ch12');
            localStorage.setItem('pixel_dj_cue_sink', 'flx4_ch34');
            localStorage.setItem('pixel_dj_audio_configured', '1');
        } else if (mk2Found && !alreadyConfigured) {
            cueState.masterTarget = 'mk2_ch12';
            cueState.sinkId = 'mk2_ch34';
            localStorage.setItem('pixel_dj_master_sink', 'mk2_ch12');
            localStorage.setItem('pixel_dj_cue_sink', 'mk2_ch34');
            localStorage.setItem('pixel_dj_audio_configured', '1');
        }

        if (masterSel) {
            const prevMaster = cueState.masterTarget || (savedCfg && savedCfg.master) || '__default__';
            masterSel.innerHTML = '';
            const mList = [];
            const seenM = new Set();
            const addM = (val, label) => {
                if (seenM.has(val)) return;
                seenM.add(val);
                mList.push({ val, label });
            };
            if (flx4Found) {
                addM('flx4_ch12', '🎛 DDJ-FLX4 — Canaux 1 & 2 (Master RCA)');
            } else if (prevMaster === 'flx4_ch12') {
                addM('flx4_ch12', '🎛 DDJ-FLX4 — Canaux 1 & 2 (débranchée)');
            }
            if (mk2Found) {
                addM('mk2_ch12', '🎛 Inpulse 200 Mk2 — Canaux 1 & 2 (Master)');
            } else if (prevMaster === 'mk2_ch12') {
                addM('mk2_ch12', '🎛 Inpulse 200 Mk2 — Canaux 1 & 2 (débranchée)');
            }
            addM('__default__', '💻 Sortie Système par défaut');
            if (snap && Array.isArray(snap.master_options)) {
                for (const mo of snap.master_options) {
                    addM(mo.id, mo.label);
                }
            } else {
                let idx = 1;
                for (const dev of cueState.browserOuts) {
                    addM(dev.deviceId, `🔊 ${dev.label || `Sortie Audio #${idx++}`}`);
                }
            }
            // Preserve any previously saved USB/Bluetooth card even while temporarily unplugged
            if (prevMaster && !seenM.has(prevMaster)) {
                const savedLbl = (savedCfg && savedCfg.master === prevMaster && savedCfg.master_label)
                    ? savedCfg.master_label
                    : `🔊 ${prevMaster}`;
                addM(prevMaster, `${savedLbl} (débranchée)`);
            }
            for (const o of mList) {
                const opt = document.createElement('option');
                opt.value = o.val;
                opt.textContent = o.label;
                masterSel.appendChild(opt);
            }
            masterSel.value = seenM.has(prevMaster) ? prevMaster : (flx4Found ? 'flx4_ch12' : '__default__');
            cueState.masterTarget = masterSel.value;
        }

        const prevCue = cueState.sinkId !== '' ? cueState.sinkId : ((savedCfg && savedCfg.configured && !localConfigured) ? (savedCfg.cue || '') : '');
        cueSel.innerHTML = '';
        const cList = [];
        const seenC = new Set();
        const addC = (val, label) => {
            if (seenC.has(val)) return;
            seenC.add(val);
            cList.push({ val, label });
        };
        if (flx4Found) {
            addC('flx4_ch34', '🎧 DDJ-FLX4 — Canaux 3 & 4 (Sortie Écouteurs)');
        } else if (prevCue === 'flx4_ch34') {
            addC('flx4_ch34', '🎧 DDJ-FLX4 — Canaux 3 & 4 (débranchée)');
        }
        if (mk2Found) {
            addC('mk2_ch34', '🎧 Inpulse 200 Mk2 — Canaux 3 & 4 (Écouteurs)');
        } else if (prevCue === 'mk2_ch34') {
            addC('mk2_ch34', '🎧 Inpulse 200 Mk2 — Canaux 3 & 4 (débranchée)');
        }
        addC('', 'Sortie : Même carte (Standard)');
        addC('__split__', '🔀 Split Mono (Casque G / Master D)');

        if (snap && Array.isArray(snap.cue_options)) {
            for (const co of snap.cue_options) {
                addC(co.id, co.label);
            }
        } else {
            let idx = 1;
            for (const dev of cueState.browserOuts) {
                addC(dev.deviceId, `🎧 ${dev.label || `Sortie Audio #${idx++}`}`);
            }
        }
        // Preserve any previously saved headphone card even while temporarily unplugged
        if (prevCue && !seenC.has(prevCue)) {
            const savedLbl = (savedCfg && savedCfg.cue === prevCue && savedCfg.cue_label)
                ? savedCfg.cue_label
                : `🎧 ${prevCue}`;
            addC(prevCue, `${savedLbl} (débranchée)`);
        }

        for (const o of cList) {
            const opt = document.createElement('option');
            opt.value = o.val;
            opt.textContent = o.label;
            cueSel.appendChild(opt);
        }
        cueSel.value = seenC.has(prevCue) ? prevCue : (flx4Found ? 'flx4_ch34' : '');
        cueState.sinkId = cueSel.value;

        // Pre-apply OS PipeWire default sink right away even before AudioContext starts (without overwriting saved config unless auto-configured)
        await postBackendAudioRouting(cueState.masterTarget, cueState.sinkId, true, !alreadyConfigured && (flx4Found || mk2Found));
        const hintEl = document.getElementById('cue-status-hint');
        if (hintEl && !ctx) {
            if (cueState.masterTarget === 'flx4_ch12' && cueState.sinkId === 'flx4_ch34') {
                hintEl.textContent = flx4Found
                    ? '✅ Prêt : Master → FLX4 Canaux 1-2 · Écouteurs → FLX4 Canaux 3-4'
                    : '🎛 Config FLX4 1-2 / 3-4 mémorisée (débranchée) — sortie PC active';
            } else if (cueState.masterTarget === 'mk2_ch12' && cueState.sinkId === 'mk2_ch34') {
                hintEl.textContent = mk2Found
                    ? '✅ Prêt : Master → Inpulse Mk2 Canaux 1-2 · Écouteurs → Canaux 3-4'
                    : '🎛 Config Inpulse Mk2 mémorisée (débranchée) — sortie PC active';
            }
        }
    }

    function toggleDeckPFL(id) {
        ensureAudioContext();
        const d = decks[id];
        if (!d) return;
        d.pflActive = !d.pflActive;
        const btn = document.getElementById(`${id}-pfl`);
        if (btn) btn.classList.toggle('active', d.pflActive);
        applyCueRouting();
        if (typeof syncFLX4Leds === 'function') syncFLX4Leds();
    }

    function stopLibraryPrelisten() {
        if (cueState.libAudio) {
            try { cueState.libAudio.pause(); } catch (_) {}
            cueState.libAudio.removeAttribute('src');
        }
        cueState.libTrack = null;
        const bar = document.getElementById('lib-prelisten-bar');
        if (bar) bar.classList.add('hidden');
        updateCueDeckGains();
        renderLibraryRows();
    }

    async function toggleLibraryPrelisten(track) {
        if (!track || !track.path) return;
        if (cueState.libTrack && cueState.libTrack.path === track.path) {
            stopLibraryPrelisten();
            return;
        }
        ensureAudioContext();
        if (ctx && ctx.state === 'suspended') await ctx.resume();
        cueState.libTrack = track;
        const bar = document.getElementById('lib-prelisten-bar');
        const titleEl = document.getElementById('lib-prelisten-title');
        if (bar) bar.classList.remove('hidden');
        if (titleEl) titleEl.textContent = `🎧 ${track.artist ? `${track.artist} — ` : ''}${track.title || 'Pré-écoute'}`;

        cueState.libAudio.src = `/api/dj/stream?path=${encodeURIComponent(track.path)}`;
        const seekOnReady = () => {
            if (track.intro_trim > 0.5 && track.intro_trim < (cueState.libAudio.duration || 999) - 5) {
                cueState.libAudio.currentTime = track.intro_trim;
            }
        };
        cueState.libAudio.addEventListener('loadedmetadata', seekOnReady, { once: true });
        applyAllInputNorm();
        await applyCueRouting();
        try { await cueState.libAudio.play(); } catch (_) {}
        renderLibraryRows();
    }

    function getDeckRate(deck) {
        return deck.playbackRate || 1.0;
    }

    function getDeckDuration(deck) {
        if (deck.autoSeg) {
            const m = deck.autoSeg.meta || {};
            if (m.handoff_sec > 0 && m.duration > 0) return m.duration;
            return deck.autoSeg.duration || 0;
        }
        if (deck.audioBuffer) return deck.audioBuffer.duration || 0;
        return deck.audio.duration || (deck.track ? deck.track.duration : 0) || 0;
    }

    function getDeckPositionAtCtx(deck, targetCtxTime) {
        if (deck.autoSeg && ctx) {
            const m = deck.autoSeg.meta || {};
            if (m.handoff_sec > 0) {
                const hRate = m.handoff_rate > 0 ? m.handoff_rate : 1.0;
                const totalDur = m.duration || (m.handoff_sec + (deck.autoSeg.duration || 0) * hRate);
                const rel = Math.max(0, targetCtxTime - deck.autoSeg.startCtxTime);
                return Math.max(0, Math.min(totalDur, m.handoff_sec + rel * hRate));
            }
            const dur = deck.autoSeg.duration || 0;
            return Math.max(0, Math.min(dur, targetCtxTime - deck.autoSeg.startCtxTime));
        }
        if (deck.manualPlay && ctx) {
            const mp = deck.manualPlay;
            let pos;
            if (targetCtxTime < mp.anchorCtxTime) {
                pos = (mp.prevEndOffsetSec !== undefined)
                    ? mp.prevEndOffsetSec - (mp.anchorCtxTime - targetCtxTime) * (mp.prevRate || mp.playbackRate)
                    : mp.anchorOffsetSec;
            } else {
                pos = mp.anchorOffsetSec + (targetCtxTime - mp.anchorCtxTime) * mp.playbackRate;
            }
            if (deck.loopActive && deck.loopEnd > deck.loopStart && pos >= deck.loopStart) {
                pos = deck.loopStart + ((pos - deck.loopStart) % (deck.loopEnd - deck.loopStart));
            }
            const dur = getDeckDuration(deck);
            return dur > 0 ? Math.min(dur, Math.max(0, pos)) : Math.max(0, pos);
        }
        if (deck.audioBuffer) return deck.manualOffset || 0;
        return deck.audio.currentTime || 0;
    }

    function getDeckPosition(deck) {
        return getDeckPositionAtCtx(deck, ctx ? ctx.currentTime : 0);
    }

    function isDeckPlaying(deck) {
        return !!(deck.autoSeg || deck.manualPlay || !deck.audio.paused);
    }

    function setPlayBtnState(id, label, isPlaying) {
        const btn = document.getElementById(`${id}-play`);
        if (btn) {
            const key = id === 'a' ? 'D' : 'L';
            btn.innerHTML = `${escapeHtml(label)} <small class="kbd-hint">${key}</small>`;
            btn.classList.toggle('playing', !!isPlaying);
        }
        if (typeof syncMk2Leds === 'function') syncMk2Leds();
        if (typeof syncFLX4Leds === 'function') syncFLX4Leds();
    }

    function stopManualAudioSource(id, preserveOffset = true, fadeOutSec = 0, atCtxTime = null) {
        const deck = decks[id];
        if (!deck) return;
        const wasPlaying = isDeckPlaying(deck);
        if (deck.manualPlay) {
            const mp = deck.manualPlay;
            const now = ctx ? ctx.currentTime : 0;
            const tStop = (atCtxTime && ctx) ? Math.max(now + 0.005, atCtxTime) : now;
            if (preserveOffset) {
                deck.manualOffset = getDeckPositionAtCtx(deck, tStop);
            }
            deck.manualPlay = null;
            try { mp.source.onended = null; } catch (_) {}
            if (fadeOutSec > 0 && mp.fadeGain && ctx) {
                try {
                    const curG = Math.max(0.001, mp.fadeGain.gain.value || 1.0);
                    mp.fadeGain.gain.cancelScheduledValues(now);
                    mp.fadeGain.gain.setValueAtTime(curG, now);
                    mp.fadeGain.gain.setValueAtTime(curG, tStop);
                    mp.fadeGain.gain.linearRampToValueAtTime(0.0, tStop + fadeOutSec);
                    mp.source.stop(tStop + fadeOutSec + 0.03);
                    const waitMs = Math.max(150, Math.ceil((tStop + fadeOutSec - now + 0.25) * 1000));
                    setTimeout(() => {
                        try { mp.source.disconnect(); } catch (_) {}
                        try { mp.fadeGain.disconnect(); } catch (_) {}
                    }, waitMs);
                } catch (_) {
                    try { mp.source.stop(); } catch (_) {}
                    try { mp.source.disconnect(); } catch (_) {}
                    try { mp.fadeGain.disconnect(); } catch (_) {}
                }
            } else {
                try { mp.source.stop(); } catch (_) {}
                try { mp.source.disconnect(); } catch (_) {}
                if (mp.fadeGain) { try { mp.fadeGain.disconnect(); } catch (_) {} }
            }
        }
        if (!deck.audio.paused) {
            if (preserveOffset) deck.manualOffset = deck.audio.currentTime || deck.manualOffset || 0;
            deck.audio.pause();
        }
        deck.playing = false;
        if (!deck.autoSeg) {
            setPlayBtnState(id, '▶ PLAY', false);
        }
        if (wasPlaying) renderLibraryRows();
    }

    function startManualAudioSource(id, startOffsetSec, startCtxTime, fadeInSec = 0, targetGain = 1.0) {
        ensureAudioContext();
        const deck = decks[id];
        if (!deck || !deck.audioBuffer || !ctx) return false;
        const wasPlaying = isDeckPlaying(deck);
        const oldMp = deck.manualPlay;
        const now = ctx.currentTime;
        const buf = deck.audioBuffer;
        const offset = Math.max(0, Math.min(Math.max(0, buf.duration - 0.1), startOffsetSec || 0));
        const launchAt = Math.max(now + 0.012, startCtxTime || (now + 0.015));
        const rate = getDeckRate(deck);
        const prevEndOffsetSec = oldMp ? getDeckPositionAtCtx(deck, launchAt) : offset;
        const prevRate = oldMp ? oldMp.playbackRate : rate;
        const peakGain = (Number.isFinite(targetGain) && targetGain > 0) ? Math.max(0.15, Math.min(4.0, targetGain)) : 1.0;

        if (!deck.audio.paused) deck.audio.pause();
        if (oldMp) {
            oldMp.source.onended = null;
            try { oldMp.source.stop(launchAt); } catch (_) { try { oldMp.source.stop(); } catch (_) {} }
            if (oldMp.fadeGain) {
                const cleanMs = Math.max(80, Math.ceil((launchAt - now + 0.1) * 1000));
                setTimeout(() => {
                    try { oldMp.source.disconnect(); } catch (_) {}
                    try { oldMp.fadeGain.disconnect(); } catch (_) {}
                }, cleanMs);
            }
        }

        if (!deck.nodes) initDeckAudio(deck);
        if (ctx.state === 'suspended') {
            try { ctx.resume(); } catch (_) {}
        }
        if (!mixInFlight) {
            const curXfEl = document.getElementById('crossfader');
            if (curXfEl) {
                const { gainA, gainB } = computeCrossfaderGains(curXfEl.value);
                if (decks.a.nodes) decks.a.nodes.xfGain.gain.setTargetAtTime(gainA, now, 0.01);
                if (decks.b.nodes) decks.b.nodes.xfGain.gain.setTargetAtTime(gainB, now, 0.01);
            }
            const curVolEl = document.getElementById(`${id}-vol`);
            if (curVolEl && deck.nodes.chFaderGain) {
                const v = Math.max(0, Math.min(1, parseFloat(curVolEl.value)));
                if (Number.isFinite(v)) deck.nodes.chFaderGain.gain.setTargetAtTime(v, now, 0.01);
            }
        }
        const src = ctx.createBufferSource();
        src.buffer = buf;
        src.playbackRate.setValueAtTime(rate, now);
        if (deck.loopActive && deck.loopEnd > deck.loopStart && deck.loopEnd <= buf.duration) {
            src.loop = true;
            src.loopStart = deck.loopStart;
            src.loopEnd = deck.loopEnd;
        }
        const fadeGain = ctx.createGain();
        if (fadeInSec > 0) {
            fadeGain.gain.setValueAtTime(0.0, now);
            fadeGain.gain.setValueAtTime(0.0, launchAt);
            fadeGain.gain.linearRampToValueAtTime(peakGain, launchAt + fadeInSec);
        } else {
            fadeGain.gain.setValueAtTime(peakGain, now);
        }
        src.connect(fadeGain);
        fadeGain.connect(deck.nodes.inputNormGain || deck.nodes.eqLow);
        src.start(launchAt, offset);

        const mp = {
            source: src,
            fadeGain,
            anchorCtxTime: launchAt,
            anchorOffsetSec: offset,
            playbackRate: rate,
            prevEndOffsetSec,
            prevRate,
        };
        deck.manualPlay = mp;
        deck.manualOffset = offset;
        deck.playing = true;

        src.onended = () => {
            if (deck.manualPlay === mp) {
                deck.manualPlay = null;
                deck.manualOffset = 0;
                deck.playing = false;
                try { src.disconnect(); } catch (_) {}
                try { fadeGain.disconnect(); } catch (_) {}
                setPlayBtnState(id, '▶ PLAY', false);
                renderLibraryRows();
            }
        };

        setPlayBtnState(id, '⏸ PAUSE', true);
        if (recStartMs > 0 && recTracklist.length === 0 && deck.track) {
            appendRecTracklist(deck.track);
        }
        if (!wasPlaying) renderLibraryRows();
        return true;
    }

    function seekManualDeck(id, targetSec) {
        const deck = decks[id];
        if (!deck) return;
        const dur = getDeckDuration(deck);
        const clamped = Math.max(0, Math.min(dur > 0 ? dur - 0.05 : targetSec, targetSec));
        deck.manualOffset = clamped;
        if (deck.audioBuffer) {
            if (deck.manualPlay && ctx) {
                startManualAudioSource(id, clamped, ctx.currentTime + 0.015);
            }
        } else {
            deck.audio.currentTime = clamped;
        }
    }

    function buildScrollDataFromBuffer(audioBuffer, bpmHint) {
        if (!audioBuffer) return null;
        const sr = audioBuffer.sampleRate;
        const dur = audioBuffer.duration;
        const stepSec = 0.01;
        const nBuckets = Math.floor(dur / stepSec);
        if (nBuckets < 20) return null;

        const ch0 = audioBuffer.getChannelData(0);
        const ch1 = audioBuffer.numberOfChannels > 1 ? audioBuffer.getChannelData(1) : ch0;
        const samplesPerBucket = Math.max(8, Math.floor(sr * stepSec));
        const ds = Math.max(1, Math.floor(samplesPerBucket / 48));
        const effRate = sr / ds;
        const alpha = 1.0 - Math.exp((-2.0 * Math.PI * 160.0) / effRate);

        const env = new Float32Array(nBuckets);
        const bassRms = new Float32Array(nBuckets);
        const fullRms = new Float32Array(nBuckets);
        let lp = 0;

        for (let b = 0; b < nBuckets; b++) {
            const start = Math.floor(b * stepSec * sr);
            const end = Math.min(ch0.length, start + samplesPerBucket);
            let peak = 0;
            let sumBassSq = 0;
            let sumFullSq = 0;
            let cnt = 0;
            for (let i = start; i < end; i += ds) {
                const s = 0.5 * (ch0[i] + ch1[i]);
                const a = s < 0 ? -s : s;
                if (a > peak) peak = a;
                lp += alpha * (s - lp);
                sumBassSq += lp * lp;
                sumFullSq += s * s;
                cnt++;
            }
            env[b] = Math.min(1.0, peak * 1.08);
            bassRms[b] = cnt > 0 ? Math.sqrt(sumBassSq / cnt) : 0;
            fullRms[b] = cnt > 0 ? Math.sqrt(sumFullSq / cnt) : 0;
        }

        const bass = new Float32Array(nBuckets);
        const onset = new Float32Array(nBuckets);
        let maxB = 1e-6;
        let maxO = 1e-6;
        for (let b = 2; b < nBuckets; b++) {
            const ob = Math.max(0, bassRms[b] - bassRms[b - 2]);
            const of = Math.max(0, fullRms[b] - fullRms[b - 2]);
            const comb = 0.72 * ob + 0.28 * of;
            bass[b] = ob;
            onset[b] = comb;
            if (ob > maxB) maxB = ob;
            if (comb > maxO) maxO = comb;
        }
        for (let b = 0; b < nBuckets; b++) {
            bass[b] /= maxB;
            onset[b] /= maxO;
        }

        // Autocorrelation tempo detection in [75..160] BPM, gently favoring bpmHint octave if valid
        const lagMin = Math.max(10, Math.round((60.0 / 160.0) / stepSec));
        const lagMax = Math.min(nBuckets - 10, Math.round((60.0 / 75.0) / stepSec));
        const scanStart = Math.max(0, Math.min(nBuckets - 1500, Math.round(5.0 / stepSec)));
        const scanEnd = Math.min(nBuckets, scanStart + 4000);
        let bestLag = Math.round(0.5 / stepSec);
        let bestCorr = -1;
        for (let lag = lagMin; lag <= lagMax; lag++) {
            let c = 0;
            for (let f = scanStart; f < scanEnd - lag; f++) c += onset[f] * onset[f + lag];
            const candBpm = 60.0 / (lag * stepSec);
            let prior = 1.0;
            if (bpmHint >= 55 && bpmHint <= 210) {
                if (Math.abs(candBpm - bpmHint) <= 4.5) prior = 1.18;
                else if (Math.abs(candBpm * 2.0 - bpmHint) <= 5.0 || Math.abs(candBpm * 0.5 - bpmHint) <= 5.0) prior = 1.08;
            }
            if (c * prior > bestCorr) { bestCorr = c * prior; bestLag = lag; }
        }
        const periodFrames = bestLag;
        const resolvedBpm = 60.0 / (periodFrames * stepSec);

        // Ellis 2007 DP Beat Tracker across the whole track (~15ms)
        const sm = new Float32Array(nBuckets);
        for (let b = 1; b < nBuckets - 1; b++) {
            sm[b] = 0.25 * onset[b - 1] + 0.5 * onset[b] + 0.25 * onset[b + 1];
        }
        const dpScore = new Float32Array(nBuckets);
        const backLink = new Int32Array(nBuckets).fill(-1);
        const minDt = Math.max(20, Math.floor(periodFrames * 0.88));
        const maxDt = Math.min(120, Math.ceil(periodFrames * 1.12));
        const tightness = 12.0;

        for (let t = 0; t < nBuckets; t++) {
            let bestPrev = -1;
            let bestVal = 0;
            if (t >= minDt) {
                for (let dt = minDt; dt <= maxDt; dt++) {
                    const p = t - dt;
                    if (p < 0) break;
                    const ratio = dt / periodFrames;
                    const lnr = Math.log(ratio);
                    const val = dpScore[p] - tightness * lnr * lnr;
                    if (bestPrev < 0 || val > bestVal) {
                        bestVal = val;
                        bestPrev = p;
                    }
                }
            }
            dpScore[t] = sm[t] + (bestPrev >= 0 ? bestVal : 0);
            backLink[t] = bestPrev;
        }

        let endFrame = nBuckets - 1;
        let maxEnd = -1e9;
        for (let t = Math.max(0, nBuckets - periodFrames * 2); t < nBuckets; t++) {
            if (dpScore[t] > maxEnd) { maxEnd = dpScore[t]; endFrame = t; }
        }
        const frames = [];
        for (let c = endFrame; c >= 0; c = backLink[c]) frames.push(c);
        frames.reverse();

        // Filter out empty frame 0 if track begins in silence
        const beatList = [];
        for (const f of frames) {
            if (beatList.length === 0 && f === 0 && sm[0] < 0.05) continue;
            beatList.push(f * stepSec);
        }
        const beats = new Float32Array(beatList);
        return { env, bass, stepSec, bpm: resolvedBpm, beats };
    }

    function lowerBoundBeatIdx(beats, targetSec) {
        let lo = 0;
        let hi = beats.length;
        while (lo < hi) {
            const mid = (lo + hi) >> 1;
            if (beats[mid] < targetSec) lo = mid + 1;
            else hi = mid;
        }
        return lo;
    }

    function getLocalBeatBPM(scrollData, posSec, fallbackBpm) {
        if (!scrollData || !scrollData.beats || scrollData.beats.length < 6) return fallbackBpm || 0;
        const beats = scrollData.beats;
        const idx = lowerBoundBeatIdx(beats, posSec);
        const start = Math.max(0, idx - 8);
        const end = Math.min(beats.length - 1, idx + 8);
        const count = end - start;
        if (count >= 4) {
            const span = beats[end] - beats[start];
            const avg = span / count;
            if (avg > 0.25 && avg < 1.5) {
                return 60.0 / avg;
            }
        }
        return scrollData.bpm || fallbackBpm || 0;
    }

    function getEffectiveBaseBPM(deck, posSec = null) {
        if (!deck || !deck.track) return 0;
        const atSec = posSec !== null ? posSec : getDeckPosition(deck);
        if (deck.scrollData && deck.scrollData.beats && deck.scrollData.beats.length >= 6) {
            const lb = getLocalBeatBPM(deck.scrollData, atSec, deck.track.bpm || deck.scrollData.bpm);
            if (lb >= 55 && lb <= 210) return lb;
        }
        if (deck.track.bpm >= 55 && deck.track.bpm <= 210) return deck.track.bpm;
        if (deck.scrollData && deck.scrollData.bpm >= 55 && deck.scrollData.bpm <= 210) return deck.scrollData.bpm;
        return 0;
    }

    function findBeatFromGrid(deck, targetSec, forwardOnly = false, minFloorSec = 0) {
        const beats = deck && deck.scrollData && deck.scrollData.beats;
        if (beats && beats.length >= 4) {
            const floor = Math.max(0, minFloorSec || 0);
            if (forwardOnly) {
                const idx = lowerBoundBeatIdx(beats, Math.max(floor, targetSec - 0.004));
                if (idx < beats.length) return beats[idx];
                return beats[beats.length - 1];
            }
            const idx = lowerBoundBeatIdx(beats, targetSec);
            let best = beats[Math.min(idx, beats.length - 1)];
            let bestDist = Math.abs(best - targetSec);
            for (const candIdx of [idx - 1, idx, idx + 1]) {
                if (candIdx >= 0 && candIdx < beats.length) {
                    const c = beats[candIdx];
                    if (c < floor - 0.05) continue;
                    const d = Math.abs(c - targetSec);
                    if (d < bestDist) {
                        bestDist = d;
                        best = c;
                    }
                }
            }
            return best;
        }
        return findNearestBeatTime(deck.audioBuffer, targetSec, getEffectiveBaseBPM(deck, targetSec), forwardOnly, minFloorSec);
    }

    function nudgeDeckPhase(id, deltaSec) {
        const d = decks[id];
        if (!d || !d.track || autoSession.active) return;
        ensureAudioContext();
        if (d.manualPlay && ctx) {
            const swapAt = ctx.currentTime + 0.014;
            const posAtSwap = getDeckPositionAtCtx(d, swapAt);
            const dur = getDeckDuration(d);
            const target = Math.max(0, Math.min(dur > 0 ? dur - 0.05 : posAtSwap + deltaSec, posAtSwap + deltaSec));
            startManualAudioSource(id, target, swapAt);
        } else {
            seekManualDeck(id, getDeckPosition(d) + deltaSec);
        }
    }

    function alignDeckPhaseOnly(targetId, masterId) {
        const dTarget = decks[targetId];
        const dMaster = decks[masterId];
        if (!dTarget || !dMaster || !dTarget.audioBuffer || !dMaster.audioBuffer || autoSession.active || !ctx) return;
        ensureAudioContext();

        const atCtx = ctx.currentTime + 0.018;
        const rateM = getDeckRate(dMaster);
        const rateT = getDeckRate(dTarget);
        const posM = dMaster.manualPlay ? getDeckPositionAtCtx(dMaster, atCtx) : getDeckPosition(dMaster);
        const posT = dTarget.manualPlay ? getDeckPositionAtCtx(dTarget, atCtx) : getDeckPosition(dTarget);

        const beatM = findBeatFromGrid(dMaster, posM, false, 0);
        const beatT = findBeatFromGrid(dTarget, posT, false, 0);
        const periodM = (60.0 / Math.max(60, getEffectiveBaseBPM(dMaster, posM) || 120)) / rateM;
        const periodT = (60.0 / Math.max(60, getEffectiveBaseBPM(dTarget, posT) || 120)) / rateT;

        let dtM = (beatM - posM) / rateM;
        let dtT = (beatT - posT) / rateT;
        let diff = dtT - dtM;
        while (diff > periodM * 0.5) diff -= periodM;
        while (diff < -periodM * 0.5) diff += periodM;
        if (Math.abs(diff) > periodT * 0.5) {
            diff = diff > 0 ? diff - periodT : diff + periodT;
        }

        const newOffset = Math.max(0, Math.min(getDeckDuration(dTarget) - 0.1, posT + diff * rateT));
        if (dTarget.manualPlay) {
            startManualAudioSource(targetId, newOffset, atCtx);
        } else {
            seekManualDeck(targetId, newOffset);
        }
        dTarget.syncLockMsg = `⌖ BIPS ALIGNÉS (${Math.round(diff * 1000)}ms)`;
        dTarget.syncLockUntil = performance.now() + 2200;
    }

    function findNearestBeatTime(audioBuffer, approxSec, bpmHint, forwardOnly = false, minFloorSec = 0) {
        if (!audioBuffer) return Math.max(minFloorSec, approxSec || 0);
        const sr = audioBuffer.sampleRate;
        const dur = audioBuffer.duration;
        const target = Math.max(0, Math.min(dur - 0.5, approxSec || 0));
        const winStart = Math.max(0, target - 2.4);
        const winEnd = Math.min(dur, target + 3.4);
        if (winEnd - winStart < 1.0) return Math.max(minFloorSec, target);

        const ch0 = audioBuffer.getChannelData(0);
        const ch1 = audioBuffer.numberOfChannels > 1 ? audioBuffer.getChannelData(1) : ch0;
        const ds = Math.max(1, Math.round(sr / 4000));
        const dsRate = sr / ds;
        const s0 = Math.floor(winStart * sr);
        const s1 = Math.min(ch0.length, Math.floor(winEnd * sr));
        const dsLen = Math.floor((s1 - s0) / ds);
        if (dsLen < 200) return Math.max(minFloorSec, target);

        // Isolate low-frequency kick energy (1-pole LP ~145 Hz) in 5ms frames
        const alpha = 1.0 - Math.exp((-2.0 * Math.PI * 145.0) / dsRate);
        const hop = Math.max(1, Math.round(dsRate * 0.005));
        const hopSec = hop / dsRate;
        const nFrames = Math.floor(dsLen / hop);
        const rms = new Float32Array(nFrames);
        let lp = 0;
        let idx = s0;
        for (let f = 0; f < nFrames; f++) {
            let sumSq = 0;
            for (let k = 0; k < hop; k++) {
                const sample = 0.5 * (ch0[idx] + ch1[idx]);
                lp += alpha * (sample - lp);
                sumSq += lp * lp;
                idx += ds;
            }
            rms[f] = Math.sqrt(sumSq / hop);
        }

        const onset = new Float32Array(nFrames);
        let maxOnset = 1e-6;
        for (let f = 2; f < nFrames; f++) {
            const v = Math.max(0, rms[f] - rms[f - 2]);
            onset[f] = v;
            if (v > maxOnset) maxOnset = v;
        }
        for (let f = 0; f < nFrames; f++) onset[f] /= maxOnset;

        let bpm = (bpmHint && bpmHint >= 55 && bpmHint <= 210) ? bpmHint : 0;
        if (!bpm) {
            // Quick autocorrelation BPM fallback when track wasn't HPSS-analyzed yet
            let bestLag = Math.round(0.5 / hopSec);
            let bestCorr = -1;
            const lagMin = Math.max(10, Math.round((60.0 / 160.0) / hopSec));
            const lagMax = Math.min(nFrames - 10, Math.round((60.0 / 75.0) / hopSec));
            for (let lag = lagMin; lag <= lagMax; lag++) {
                let c = 0;
                for (let f = 0; f < nFrames - lag; f++) c += onset[f] * onset[f + lag];
                if (c > bestCorr) { bestCorr = c; bestLag = lag; }
            }
            bpm = 60.0 / (bestLag * hopSec);
        }

        const period = 60.0 / bpm;
        const stepFrames = Math.max(1, Math.round(period / hopSec));
        let bestPhi = 0;
        let bestScore = -1;
        for (let phi = 0; phi < stepFrames; phi++) {
            let score = 0;
            let count = 0;
            for (let f = phi; f < nFrames; f += stepFrames) {
                let localMax = 0;
                for (let d = -2; d <= 2; d++) {
                    const j = f + d;
                    if (j >= 0 && j < nFrames && onset[j] > localMax) localMax = onset[j];
                }
                score += localMax;
                count++;
            }
            if (count > 0 && score / count > bestScore) {
                bestScore = score / count;
                bestPhi = phi;
            }
        }

        const anchorSec = winStart + bestPhi * hopSec;
        const firstBeatIdx = Math.ceil((Math.max(minFloorSec, target) - anchorSec) / period) - (forwardOnly ? 0 : 1);
        const candidates = [];
        for (let k = firstBeatIdx - 2; k <= firstBeatIdx + 4; k++) {
            const bt = anchorSec + k * period;
            if (bt >= 0 && bt < dur - 0.1) candidates.push(bt);
        }
        if (!candidates.length) return Math.max(minFloorSec, target);

        if (forwardOnly) {
            for (const c of candidates) {
                if (c >= Math.max(minFloorSec, target - 0.004)) return c;
            }
            return candidates[candidates.length - 1];
        }

        let chosen = candidates[0];
        let bestDist = Infinity;
        for (const c of candidates) {
            if (c < minFloorSec - 0.05) continue;
            const d = Math.abs(c - target);
            if (d < bestDist) {
                bestDist = d;
                chosen = c;
            }
        }
        return chosen;
    }

    function setDeckPlaybackRate(id, rawRatio) {
        const ratio = Math.max(0.75, Math.min(1.25, Number(rawRatio) || 1.0));
        const deck = decks[id];
        if (deck.manualPlay && ctx) {
            const now = ctx.currentTime;
            const mp = deck.manualPlay;
            if (now >= mp.anchorCtxTime) {
                mp.anchorOffsetSec = getDeckPositionAtCtx(deck, now);
                mp.anchorCtxTime = now;
            }
            mp.playbackRate = ratio;
            try {
                mp.source.playbackRate.cancelScheduledValues(now);
                mp.source.playbackRate.setTargetAtTime(ratio, now, 0.006);
            } catch (_) {}
        }
        deck.playbackRate = ratio;
        deck.audio.playbackRate = ratio;
        const pitchEl = document.getElementById(`${id}-pitch`);
        if (pitchEl) pitchEl.value = ratio.toFixed(4);
        const diffPct = (ratio - 1.0) * 100;
        const absPct = Math.abs(diffPct) < 0.005 ? 0 : diffPct;
        const sign = absPct > 0 ? '+' : '';
        const valEl = document.getElementById(`${id}-pitch-val`);
        if (valEl) valEl.textContent = `${sign}${absPct.toFixed(2)}%`;
        updateDeckBPMDisplay(deck);
        return ratio;
    }

    function adjustDeckTempoUnit(id, deltaUnit) {
        const deck = decks[id];
        const base = getEffectiveBaseBPM(deck);
        const rate = getDeckRate(deck);
        let nextRatio = rate;
        if (base > 0) {
            const curEff = base * rate;
            const targetEff = Math.max(40, curEff + deltaUnit);
            nextRatio = targetEff / base;
        } else {
            nextRatio = rate + deltaUnit * 0.01;
        }
        setDeckPlaybackRate(id, nextRatio);
    }

    async function loadTrackToDeck(id, track, autoCue = true) {
        ensureAudioContext();
        const deck = decks[id];
        if (!deck) return false;
        if (isDeckPlaying(deck)) {
            deck.syncLockMsg = `🔒 DECK ${id.toUpperCase()} EN ÉCOUTE — Mets en pause d'abord`;
            deck.syncLockUntil = performance.now() + 2600;
            return false;
        }
        stopManualAudioSource(id, false);

        deck.track = track;
        deck.audioBuffer = null;
        deck.loudness = null;
        deck.scrollData = null;
        deck.gridCache = null;
        deck.loadGen = (deck.loadGen || 0) + 1;
        const myLoadGen = deck.loadGen;
        deck.loopActive = false;
        deck.loopInPending = false;
        deck.beatLoopSize = null;
        deck.hotcues = new Array(8).fill(null);
        deck.autoQueued = false;
        deck.manualOffset = (autoCue && track.intro_trim > 0.5) ? track.intro_trim : 0;
        deck.cuePointSec = deck.manualOffset;
        deck.cfxValue = 0;
        document.getElementById(`${id}-loop`).classList.remove('active');

        document.getElementById(`${id}-title`).textContent = track.title || 'Sans titre';
        document.getElementById(`${id}-artist`).textContent = track.artist || track.folder || 'Artiste inconnu';
        if (typeof updateConsoleCompactSummary === 'function') updateConsoleCompactSummary();
        if (typeof clearFLX4TempoSyncAnchor === 'function') clearFLX4TempoSyncAnchor(id);
        setDeckPlaybackRate(id, 1.0);
        applyDeckInputNorm(id);
        document.getElementById(`${id}-key`).textContent = track.camelot || track.key || '--';
        document.getElementById(`${id}-sync`).classList.remove('synced');

        deck.audio.src = `/api/dj/stream?path=${encodeURIComponent(track.path)}`;

        // Reset EQ & CFX subtly on newly loaded deck
        document.getElementById(`${id}-eq-low`).value = '0';
        document.getElementById(`${id}-eq-mid`).value = '0';
        document.getElementById(`${id}-eq-high`).value = '0';
        const cfxEl = document.getElementById(`${id}-cfx`);
        if (cfxEl) cfxEl.value = '0';
        if (deck.nodes && ctx) {
            deck.nodes.eqLow.gain.setValueAtTime(0, ctx.currentTime);
            deck.nodes.eqMid.gain.setValueAtTime(0, ctx.currentTime);
            deck.nodes.eqHigh.gain.setValueAtTime(0, ctx.currentTime);
            deck.nodes.sweepFilter.type = 'highpass';
            deck.nodes.sweepFilter.frequency.setValueAtTime(20, ctx.currentTime);
            deck.nodes.sweepFilter.Q.setValueAtTime(0.707, ctx.currentTime);
        }
        if (typeof notifyFLX4TrackLoaded === 'function') notifyFLX4TrackLoaded(id);

        const myTrackPath = track.path;
        deck.decodePromise = (async () => {
            try {
                const res = await fetch(`/api/dj/stream?path=${encodeURIComponent(myTrackPath)}`);
                if (!res.ok) return null;
                const raw = await res.arrayBuffer();
                if (!deck.track || deck.track.path !== myTrackPath || deck.loadGen !== myLoadGen || autoSession.active || !ctx) return null;
                const buf = await ctx.decodeAudioData(raw);
                if (!deck.track || deck.track.path !== myTrackPath || deck.loadGen !== myLoadGen || autoSession.active) return null;
                deck.audioBuffer = buf;
                deck.loudness = measureBufferLoudness(buf);
                applyDeckInputNorm(id);
                deck.scrollData = buildScrollDataFromBuffer(buf, track.bpm || 0);
                deck.gridCache = null;
                if (!deck.track.duration || deck.track.duration < 5) deck.track.duration = buf.duration;
                if (!deck.peaks || !deck.peaks.length) deck.peaks = computePeaksFromBuffer(buf, 2400);
                if (autoCue && !deck.manualPlay) {
                    const baseCue = track.intro_trim > 0.5 && track.intro_trim < buf.duration - 5 ? track.intro_trim : 0;
                    const floor = track.intro_trim > 0.5 ? Math.max(0, track.intro_trim - 0.1) : 0;
                    deck.manualOffset = findBeatFromGrid(deck, baseCue, false, floor);
                }
                updateDeckBPMDisplay(deck);
                drawWaveform(deck);
                drawDualScrollingWaveform();
                return buf;
            } catch (_) {
                return null;
            }
        })();

        deck.peaks = [];
        try {
            const res = await fetch(`/api/dj/waveform?path=${encodeURIComponent(track.path)}&buckets=2400`);
            if (res.ok && deck.loadGen === myLoadGen && !autoSession.active) {
                const wf = await res.json();
                if (deck.loadGen !== myLoadGen || autoSession.active) return;
                deck.peaks = wf.peaks || [];
                if (wf.duration && (!deck.track.duration || deck.track.duration < 5)) {
                    deck.track.duration = wf.duration;
                }
            }
        } catch (_) {}

        if (autoCue && track.intro_trim > 0.5) {
            const setCue = () => {
                if (deck.audio.duration && track.intro_trim < deck.audio.duration - 10) {
                    deck.audio.currentTime = track.intro_trim;
                }
            };
            if (deck.audio.readyState >= 1) setCue();
            else deck.audio.addEventListener('loadedmetadata', setCue, { once: true });
        }
        drawWaveform(deck);
        if (id === activeMasterDeck) renderLibraryRows();
        return true;
    }

    function updateDeckBPMDisplay(deck) {
        const base = getEffectiveBaseBPM(deck);
        const eff = base > 0 ? (base * getDeckRate(deck)).toFixed(1) : '--.-';
        document.getElementById(`${deck.id}-bpm`).textContent = `${eff} BPM`;
    }

    async function togglePlay(id) {
        ensureAudioContext();
        if (ctx && ctx.state === 'suspended') await ctx.resume();
        if (cueState.sinkId && cueState.sinkId !== '__split__' && cueState.cueAudioEl && cueState.cueAudioEl.paused) {
            applyCueRouting();
        }
        if (autoSession.active) return;

        const deck = decks[id];
        if (!deck.track) return;

        if (isDeckPlaying(deck)) {
            stopManualAudioSource(id, true);
            return;
        }

        if (!deck.audioBuffer && deck.decodePromise) {
            const alertEl = document.getElementById(`${id}-mix-alert`);
            if (alertEl) alertEl.textContent = '⏳ DÉCODAGE...';
            await deck.decodePromise;
        }

        if (!deck.audioBuffer) {
            // Fallback to HTMLAudioElement if browser failed to decode exotic codec
            deck.audio.playbackRate = getDeckRate(deck);
            deck.audio.play();
            deck.playing = true;
            setPlayBtnState(id, '⏸ PAUSE', true);
            if (recStartMs > 0 && recTracklist.length === 0) appendRecTracklist(deck.track);
            renderLibraryRows();
            return;
        }

        const otherId = id === 'a' ? 'b' : 'a';
        const otherDeck = decks[otherId];
        let launchCtx = ctx.currentTime + 0.02;
        let startOff = deck.manualOffset || 0;

        // Quantize and phase-lock onto the other playing deck's exact beat grid on the hardware audio clock
        if (isDeckPlaying(otherDeck) && otherDeck.audioBuffer) {
            const nowCtx = ctx.currentTime;
            const lookahead = 0.06;
            const otherRate = getDeckRate(otherDeck);
            const otherPosFuture = getDeckPosition(otherDeck) + lookahead * otherRate;
            const nextOtherBeat = findBeatFromGrid(otherDeck, otherPosFuture, true, otherPosFuture);
            const waitSec = Math.max(0, nextOtherBeat - otherPosFuture) / Math.max(0.5, otherRate);
            if (waitSec <= 1.6) {
                launchCtx = nowCtx + lookahead + waitSec;
            }
            const minFloor = (deck.track && deck.track.intro_trim > 0.5 && startOff >= deck.track.intro_trim - 0.2)
                ? Math.max(0, deck.track.intro_trim - 0.1)
                : 0;
            const snappedOff = findBeatFromGrid(deck, startOff, false, minFloor);
            if (Math.abs(snappedOff - startOff) <= 0.65) {
                startOff = snappedOff;
            }
            const waitMs = Math.max(0, Math.round((launchCtx - nowCtx) * 1000));
            deck.syncLockMsg = waitMs > 30 ? `⌖ SYNCHRO PIXEL SUR TEMPS (+${waitMs}ms)` : '● LANCEMENT CALÉ SUR TEMPS';
            deck.syncLockUntil = performance.now() + waitMs + 2500;
        }

        startManualAudioSource(id, startOff, launchCtx);
    }

    function syncDeckBPM(targetId) {
        ensureAudioContext();
        const otherId = targetId === 'a' ? 'b' : 'a';
        const dTarget = decks[targetId];
        const dOther = decks[otherId];
        const targetBase = getEffectiveBaseBPM(dTarget);
        const otherBase = getEffectiveBaseBPM(dOther);
        if (!dTarget.track || !dOther.track || targetBase <= 0 || otherBase <= 0) return false;

        const targetMasterBPM = otherBase * getDeckRate(dOther);
        let ratio = targetMasterBPM / targetBase;
        while (ratio < 0.72) ratio *= 2.0;
        while (ratio > 1.38) ratio /= 2.0;
        setDeckPlaybackRate(targetId, ratio);
        document.getElementById(`${targetId}-sync`).classList.add('synced');
        if (typeof armFLX4TempoSoftTakeover === 'function') armFLX4TempoSoftTakeover(targetId);
        if (typeof syncMk2Leds === 'function') syncMk2Leds();
        if (typeof syncFLX4Leds === 'function') syncFLX4Leds();

        // If both decks are currently playing in manual mode, align beat phase cleanly via zero-gap hotSwap
        if (!autoSession.active && dTarget.manualPlay && dOther.manualPlay && dTarget.audioBuffer && dOther.audioBuffer && ctx) {
            alignDeckPhaseOnly(targetId, otherId);
        }
        return true;
    }

    function toggleEffect(id, fxName, forceOn = null) {
        ensureAudioContext();
        const deck = decks[id];
        if (!deck.nodes || !ctx) return;
        const btn = document.querySelector(`.fx-btn[data-deck="${id}"][data-fx="${fxName}"]`);
        const nextState = forceOn !== null ? forceOn : !deck.fxActive[fxName];
        deck.fxActive[fxName] = nextState;
        if (btn) btn.classList.toggle('active', nextState);

        const now = ctx.currentTime;
        const bpm = deck.track && deck.track.bpm ? deck.track.bpm * getDeckRate(deck) : 120;
        const beatSec = 60.0 / Math.max(70, bpm);

        if (fxName === 'jet_flanger') {
            deck.nodes.flLfo.frequency.setValueAtTime(1.0 / (4.0 * beatSec), now);
            deck.nodes.flFb.gain.setTargetAtTime(nextState ? 0.68 : 0.0, now, 0.04);
            deck.nodes.flWet.gain.setTargetAtTime(nextState ? 0.58 : 0.0, now, 0.04);
        } else if (fxName === 'echo_out') {
            deck.nodes.echoDelay.delayTime.setValueAtTime(Math.min(1.8, beatSec * 0.5), now);
            deck.nodes.echoSend.gain.cancelScheduledValues(now);
            deck.nodes.echoFb.gain.cancelScheduledValues(now);
            deck.nodes.echoWet.gain.cancelScheduledValues(now);
            deck.nodes.echoChannelGain.gain.setTargetAtTime(1.0, now, 0.015);
            deck.nodes.echoMasterBypass.gain.setTargetAtTime(0.0, now, 0.015);
            if (nextState) {
                deck.nodes.echoSend.gain.setTargetAtTime(1.0, now, 0.025);
                deck.nodes.echoFb.gain.setTargetAtTime(0.60, now, 0.04);
                deck.nodes.echoWet.gain.setTargetAtTime(0.75, now, 0.04);
            } else {
                // Stop feeding dry audio immediately while letting feedback & wet echo dissipate smoothly
                deck.nodes.echoSend.gain.setTargetAtTime(0.0, now, 0.03);
                deck.nodes.echoFb.gain.setTargetAtTime(0.0, now, 0.72);
                deck.nodes.echoWet.gain.setTargetAtTime(0.0, now + 0.08, 0.90);
            }
        } else if (fxName === 'filter_sweep') {
            if (nextState) {
                deck.nodes.sweepFilter.type = 'highpass';
                deck.nodes.sweepFilter.Q.setTargetAtTime(1.4, now, 0.04);
                deck.nodes.sweepFilter.frequency.setTargetAtTime(1150, now, 0.35);
            } else if (Math.abs(deck.cfxValue || 0) >= 0.045) {
                setDeckCFX(id, deck.cfxValue);
            } else {
                deck.nodes.sweepFilter.type = 'highpass';
                deck.nodes.sweepFilter.Q.setTargetAtTime(0.707, now, 0.05);
                deck.nodes.sweepFilter.frequency.setTargetAtTime(20, now, 0.35);
            }
        } else if (fxName === 'vinyl_brake') {
            if (typeof deck.vinylCancel === 'function') {
                deck.vinylCancel();
                deck.vinylCancel = null;
            }
            if (nextState) {
                const startRate = getDeckRate(deck);
                const brakeDur = 0.85;
                // Balanced echo level so Dry + Echo stays at unity loudness (no volume spike)
                deck.nodes.echoDelay.delayTime.setValueAtTime(Math.min(1.4, beatSec * 0.75), now);
                deck.nodes.echoSend.gain.cancelScheduledValues(now);
                deck.nodes.echoFb.gain.cancelScheduledValues(now);
                deck.nodes.echoWet.gain.cancelScheduledValues(now);
                deck.nodes.echoSend.gain.setTargetAtTime(0.45, now, 0.03);
                deck.nodes.echoFb.gain.setTargetAtTime(0.54, now, 0.04);
                deck.nodes.echoWet.gain.setTargetAtTime(0.40, now, 0.05);

                // Smooth turntable spin-down right on the WebAudio clock (bypasses 0.80..1.20 UI pitch clamp)
                const mp = deck.manualPlay;
                if (mp && mp.source && mp.source.playbackRate) {
                    try {
                        mp.anchorOffsetSec = getDeckPositionAtCtx(deck, now);
                        mp.anchorCtxTime = now;
                        mp.source.playbackRate.cancelScheduledValues(now);
                        mp.source.playbackRate.setValueAtTime(Math.max(0.05, startRate), now);
                        mp.source.playbackRate.exponentialRampToValueAtTime(0.03, now + brakeDur);
                        mp.playbackRate = 0.28;
                    } catch (_) {}
                    if (mp.fadeGain) {
                        mp.fadeGain.gain.cancelScheduledValues(now);
                        mp.fadeGain.gain.setValueAtTime(1.0, now + brakeDur - 0.22);
                        mp.fadeGain.gain.linearRampToValueAtTime(0.0, now + brakeDur);
                    }
                } else if (deck.audio && !deck.audio.paused) {
                    deck.audio.playbackRate = 0.25;
                }

                // Cut dry feed to echo just before spin-down completes so tail rings cleanly
                deck.nodes.echoSend.gain.setTargetAtTime(0.0, now + 0.55, 0.06);

                let cancelled = false;
                const stopTimer = setTimeout(() => {
                    if (cancelled) return;
                    if (isDeckPlaying(deck)) {
                        stopManualAudioSource(id, true);
                    }
                    setDeckPlaybackRate(id, startRate);
                    if (deck.nodes && ctx) {
                        const tTail = ctx.currentTime;
                        deck.nodes.echoFb.gain.setTargetAtTime(0.0, tTail, 0.65);
                        deck.nodes.echoWet.gain.setTargetAtTime(0.0, tTail + 0.12, 0.80);
                    }
                }, Math.round(brakeDur * 1000) + 30);

                const resetTimer = setTimeout(() => {
                    if (cancelled) return;
                    if (deck.nodes && ctx) {
                        const tEnd = ctx.currentTime;
                        deck.nodes.echoChannelGain.gain.setTargetAtTime(1.0, tEnd, 0.05);
                        deck.nodes.echoMasterBypass.gain.setTargetAtTime(0.0, tEnd, 0.05);
                    }
                    deck.fxActive.vinyl_brake = false;
                    deck.vinylCancel = null;
                    if (btn) btn.classList.remove('active');
                }, 3100);

                deck.vinylCancel = () => {
                    cancelled = true;
                    clearTimeout(stopTimer);
                    clearTimeout(resetTimer);
                    setDeckPlaybackRate(id, startRate);
                };
            } else {
                deck.nodes.echoSend.gain.setTargetAtTime(0.0, now, 0.04);
                deck.nodes.echoFb.gain.setTargetAtTime(0.0, now, 0.60);
                deck.nodes.echoWet.gain.setTargetAtTime(0.0, now + 0.06, 0.75);
                if (deck.nodes && ctx) {
                    deck.nodes.echoChannelGain.gain.setTargetAtTime(1.0, now, 0.05);
                    deck.nodes.echoMasterBypass.gain.setTargetAtTime(0.0, now, 0.05);
                }
            }
        }
        if (typeof syncFLX4Leds === 'function') syncFLX4Leds();
    }

    function appendRecTracklist(track) {
        if (recStartMs <= 0 || !track) return;
        const offset = Math.max(0, (Date.now() - recStartMs) / 1000.0);
        const last = recTracklist[recTracklist.length - 1];
        if (last && last.title === track.title && Math.abs(offset - last.offset_sec) < 8.0) return;
        recTracklist.push({
            offset_sec: Math.round(offset * 10) / 10,
            title: track.title,
            artist: track.artist,
            bpm: track.bpm || 0,
            camelot: track.camelot || '',
        });
    }

    function updateMasterIndicator() {
        const nextId = activeMasterDeck === 'a' ? 'b' : 'a';
        document.getElementById('master-deck-indicator').textContent =
            `MAÎTRE : DECK ${activeMasterDeck.toUpperCase()} → ${nextId.toUpperCase()}`;
    }

    async function triggerMixNow() {
        if (mixInFlight) return;
        ensureAudioContext();
        const outId = activeMasterDeck;
        const inId = outId === 'a' ? 'b' : 'a';
        const dOut = decks[outId];
        const dIn = decks[inId];
        if (!dIn.track) {
            alert(`Charge d'abord une piste sur le Deck ${inId.toUpperCase()} !`);
            return;
        }
        mixInFlight = true;
        const mixBtn = document.getElementById('mix-now-btn');
        mixBtn.disabled = true;

        const rawMode = document.getElementById('transition-mode').value;
        const mode = rawMode === 'auto' ? 'crossfade' : rawMode;
        const durSec = parseFloat(document.getElementById('transition-dur').value || '10');

        if (!dIn.audioBuffer && dIn.decodePromise) {
            await dIn.decodePromise;
        }
        syncDeckBPM(inId);
        // Position incoming deck cleanly at Mix-In if currently paused near start
        if (!isDeckPlaying(dIn) && getDeckPosition(dIn) < 2.0 && dIn.track.intro_trim > 0.5) {
            seekManualDeck(inId, dIn.track.intro_trim);
        }
        if (!isDeckPlaying(dIn)) await togglePlay(inId);
        if (recStartMs > 0) appendRecTracklist(dIn.track);

        const xfEl = document.getElementById('crossfader');
        const startXf = parseFloat(xfEl.value);
        const endXf = inId === 'b' ? 1.0 : 0.0;

        if (mode === 'stem_echo_out') {
            // 1. Isolate vocals (~320-3200Hz bandpass) + BPM quarter-note echo chamber (60000/BPM ms)
            const bpm = dOut.track && dOut.track.bpm ? dOut.track.bpm * getDeckRate(dOut) : 120;
            const qDelay = Math.min(1.8, 60.0 / Math.max(70, bpm));
            if (dOut.nodes && ctx) {
                const now = ctx.currentTime;
                dOut.nodes.sweepFilter.type = 'bandpass';
                dOut.nodes.sweepFilter.frequency.setValueAtTime(1050, now);
                dOut.nodes.sweepFilter.Q.setValueAtTime(0.75, now);
                dOut.nodes.echoDelay.delayTime.setValueAtTime(qDelay, now);
                dOut.nodes.echoChannelGain.gain.setValueAtTime(0.0, now);
                dOut.nodes.echoMasterBypass.gain.setValueAtTime(1.0, now);
                dOut.nodes.echoSend.gain.setTargetAtTime(1.0, now, 0.01);
                dOut.nodes.echoFb.gain.setTargetAtTime(0.70, now, 0.02);
                dOut.nodes.echoWet.gain.setTargetAtTime(0.85, now, 0.02);
            }
            // Cut echo send feed shortly after T=0 so only captured phrase echoes ring for 4s
            setTimeout(() => {
                if (dOut.nodes && ctx) dOut.nodes.echoSend.gain.setTargetAtTime(0.0, ctx.currentTime, 0.02);
            }, 350);
            // 2. Fast 1.75s instrumental fade-out of A while B enters cleanly at 100% Drop-In
            animateCrossfader(startXf, endXf, 1750, () => {
                if (isDeckPlaying(dOut)) stopManualAudioSource(outId, true);
            });
            // 3. Let 4-second BPM-synced vocal echo tail decay smoothly over B
            setTimeout(() => {
                if (dOut.nodes && ctx) {
                    const now = ctx.currentTime;
                    dOut.nodes.echoSend.gain.setValueAtTime(0.0, now);
                    dOut.nodes.echoFb.gain.setTargetAtTime(0.0, now, 0.55);
                    dOut.nodes.echoWet.gain.setTargetAtTime(0.0, now, 0.65);
                    dOut.nodes.echoChannelGain.gain.setTargetAtTime(1.0, now + 1.8, 0.05);
                    dOut.nodes.echoMasterBypass.gain.setTargetAtTime(0.0, now + 1.8, 0.05);
                    dOut.nodes.sweepFilter.type = 'highpass';
                    dOut.nodes.sweepFilter.frequency.setValueAtTime(20, now);
                    dOut.nodes.sweepFilter.Q.setValueAtTime(1.4, now);
                }
                finishMix();
            }, 4000);
            return;
        }

        if (mode === 'vinyl_brake') {
            if (dOut.nodes && ctx) {
                const tNow = ctx.currentTime;
                dOut.nodes.echoChannelGain.gain.setTargetAtTime(0.0, tNow, 0.04);
                dOut.nodes.echoMasterBypass.gain.setTargetAtTime(1.0, tNow, 0.04);
            }
            toggleEffect(outId, 'vinyl_brake', true);
            // Smoothly glide crossfader over 1100ms while Track 1 actually slows down instead of cutting at t=0
            animateCrossfader(startXf, endXf, 1100, () => {
                setTimeout(finishMix, 400);
            });
            return;
        }

        if (mode === 'loop_tease') {
            // Keep outgoing foreground while incoming rides at ~70% mix for durSec, then 3.5s crossfade exit
            const teaseXf = inId === 'b' ? 0.35 : 0.65;
            animateCrossfader(startXf, teaseXf, 800, () => {
                setTimeout(() => {
                    animateCrossfader(teaseXf, endXf, 3500, () => {
                        if (isDeckPlaying(dOut)) stopManualAudioSource(outId, true);
                        finishMix();
                    });
                }, Math.max(4000, (durSec - 3.5) * 1000));
            });
            return;
        }

        // Crossfade Bass-Swap or Drop-In
        if (mode === 'crossfade' && dIn.nodes && dOut.nodes && ctx) {
            dIn.nodes.eqLow.gain.setValueAtTime(-16, ctx.currentTime);
        }
        const tStart = performance.now();
        const totalMs = Math.max(3000, durSec * 1000);
        const step = () => {
            const u = Math.min(1.0, (performance.now() - tStart) / totalMs);
            let eased = 0.5 * (1.0 - Math.cos(Math.PI * u));
            if (mode === 'drop_in') {
                // Hold outgoing strong for first 52%, then progressive fade
                eased = u < 0.52 ? (0.35 * (u / 0.52)) : (0.35 + 0.65 * ((u - 0.52) / 0.48));
            }
            const curXf = startXf + (endXf - startXf) * eased;
            xfEl.value = curXf.toFixed(3);
            updateCrossfaderGain(curXf);

            if (mode === 'crossfade' && dIn.nodes && dOut.nodes && ctx && u >= 0.48) {
                dIn.nodes.eqLow.gain.setTargetAtTime(0, ctx.currentTime, 0.25);
                dOut.nodes.eqLow.gain.setTargetAtTime(-14, ctx.currentTime, 0.30);
            }
            if (u < 1.0) {
                requestAnimationFrame(step);
            } else {
                if (dOut.nodes && ctx) dOut.nodes.eqLow.gain.setValueAtTime(0, ctx.currentTime);
                if (isDeckPlaying(dOut)) stopManualAudioSource(outId, true);
                finishMix();
            }
        };
        requestAnimationFrame(step);

        function finishMix() {
            activeMasterDeck = inId;
            updateMasterIndicator();
            mixInFlight = false;
            autoTransitionInFlight = false;
            mixBtn.disabled = false;
            renderLibraryRows();
        }
    }

    function animateCrossfader(from, to, ms, onDone) {
        const xfEl = document.getElementById('crossfader');
        const t0 = performance.now();
        const tick = () => {
            const u = Math.min(1.0, (performance.now() - t0) / ms);
            const cur = from + (to - from) * (0.5 * (1.0 - Math.cos(Math.PI * u)));
            xfEl.value = cur.toFixed(3);
            updateCrossfaderGain(cur);
            if (u < 1.0) requestAnimationFrame(tick);
            else if (onDone) onDone();
        };
        requestAnimationFrame(tick);
    }

    function computePeaksFromBuffer(audioBuffer, buckets = 2400) {
        const ch = audioBuffer.getChannelData(0);
        const len = ch ? ch.length : 0;
        if (!len) return [];
        const step = Math.max(1, Math.floor(len / buckets));
        const peaks = new Array(buckets);
        for (let b = 0; b < buckets; b++) {
            const start = b * step;
            const end = Math.min(len, start + step);
            let mx = 0;
            const stride = Math.max(1, Math.floor((end - start) / 64));
            for (let i = start; i < end; i += stride) {
                const v = Math.abs(ch[i]);
                if (v > mx) mx = v;
            }
            peaks[b] = mx;
        }
        return peaks;
    }

    function updateAutoQueue(queueSnap) {
        if (!queueSnap || !Array.isArray(queueSnap.tracks)) return;
        autoSession.queue = queueSnap;
        renderAutoQueueBar();
        applyAutoQueuePreview();
    }

    function syncModeButtons() {
        const manualBtn = document.getElementById('manual-mode-btn');
        const autoBtn = document.getElementById('auto-dj-btn');
        const qBtn = document.getElementById('toggle-queue-btn');
        const dualPanel = document.getElementById('dual-scroll-panel');
        const dualBtn = document.getElementById('toggle-dual-btn');
        const isAuto = !!(autoDJ || autoSession.active || autoSession.starting);
        const showDual = !isAuto && dualPanelManualPref;

        if (manualBtn) manualBtn.classList.toggle('active', !isAuto);
        if (autoBtn) autoBtn.classList.toggle('active', isAuto);
        if (qBtn) qBtn.classList.toggle('active', queuePanelVisible);
        if (dualPanel) dualPanel.classList.toggle('hidden', !showDual);
        if (dualBtn) {
            dualBtn.classList.toggle('active', showDual);
            dualBtn.disabled = isAuto;
        }
    }

    function renderAutoQueueBar() {
        const bar = document.getElementById('auto-queue-bar');
        const list = document.getElementById('auto-queue-list');
        const badge = document.getElementById('queue-mode-badge');
        const countBadge = document.getElementById('queue-count-badge');
        if (!bar || !list) return;

        const curIdx = autoSession.currentSeg ? autoSession.currentSeg.idx : 0;
        const tracks = autoSession.active && autoSession.queue && Array.isArray(autoSession.queue.tracks)
            ? autoSession.queue.tracks
            : [];
        const remainingCount = autoSession.active ? Math.max(0, tracks.length - curIdx) : 0;
        if (countBadge) countBadge.textContent = String(remainingCount);

        syncModeButtons();

        if (!queuePanelVisible) {
            bar.classList.add('hidden');
            list.innerHTML = '';
            return;
        }
        bar.classList.remove('hidden');

        const isDisc = !!(autoSession.queue.discoteque || (document.getElementById('concierto-toggle') && document.getElementById('concierto-toggle').checked));
        const isShort = !!(autoSession.queue.short_mix || (document.getElementById('short-mix-toggle') && document.getElementById('short-mix-toggle').checked));
        if (badge) {
            if (!autoSession.active) badge.textContent = isShort ? 'Mode Manuel (⚡ Mix Courts prêt)' : 'Mode Manuel';
            else if (isDisc && isShort) badge.textContent = 'Discoteque · ⚡ Mix Courts (1er refrain)';
            else if (isShort) badge.textContent = '⚡ Mix Courts (1er refrain)';
            else if (isDisc) badge.textContent = 'Discoteque (Jingles 80s)';
            else badge.textContent = 'OpenAudio Auto-DJ';
        }

        list.innerHTML = '';
        if (!autoSession.active) {
            const emptyCard = document.createElement('div');
            emptyCard.className = 'queue-card';
            emptyCard.style.minWidth = '340px';
            emptyCard.innerHTML = `
                <div class="queue-card-top"><span>MODE MANUEL ACTIF</span><span class="mono">Crossfader libre</span></div>
                <div class="queue-card-title">Aucune file Auto-DJ active</div>
                <div class="queue-card-meta">Active <strong>AUTO-DJ</strong> (avec <strong>⚡ Mix Courts</strong> pour couper juste après le 1er refrain, ou <strong>Discoteque</strong>) pour voir la file OpenAudio.</div>
            `;
            list.appendChild(emptyCard);
            return;
        }

        const endSlice = Math.min(tracks.length, curIdx + 6);
        for (let i = curIdx; i < endSlice; i++) {
            const tr = tracks[i];
            if (!tr) continue;
            const isPlaying = i === curIdx;
            const isNext = i === curIdx + 1;
            const isReady = i <= (autoSession.queue.rendered_max_idx || 0) || !!autoSession.preloaded[i];
            const card = document.createElement('div');
            card.className = `queue-card${isPlaying ? ' playing' : ''}${isNext ? ' next' : ''}${tr.forced ? ' forced' : ''}`;

            let tag = `#${i + 1} ENSUITE`;
            if (isPlaying) tag = `▶ EN COURS · DECK ${(autoSession.currentSeg ? autoSession.currentSeg.deckId : activeMasterDeck).toUpperCase()}`;
            else if (isNext && tr.forced) tag = '🔒 IMPOSÉE · SUIVANTE';
            else if (isNext && isReady) tag = '⏭ SUIVANTE PRÊTE';
            else if (isNext) tag = '⏭ SUIVANTE AUTO';
            else if (tr.forced) tag = `🔒 IMPOSÉE #${i + 1}`;

            const note = tr.transition_note && tr.transition_note !== 'solo' ? ` · ${tr.transition_note}` : '';
            const rationaleHtml = tr.dj_rationale
                ? `<div class="queue-card-rationale" title="${escapeHtml(tr.dj_rationale)}">🧠 ${escapeHtml(tr.dj_rationale)}</div>`
                : '';
            card.innerHTML = `
                <div class="queue-card-top">
                    <span>${escapeHtml(tag)}</span>
                    <span class="mono">${tr.bpm > 0 ? `${Number(tr.bpm).toFixed(1)} BPM` : ''}${tr.camelot ? ` · ${escapeHtml(tr.camelot)}` : ''}</span>
                </div>
                <div class="queue-card-title" title="${escapeHtml(tr.title)}">${escapeHtml(tr.title || 'Sans titre')}</div>
                <div class="queue-card-meta">${escapeHtml(tr.artist || 'Artiste inconnu')}${escapeHtml(note)}</div>
                ${rationaleHtml}
            `;
            list.appendChild(card);
        }
    }

    function applyAutoQueuePreview() {
        if (!autoSession.active) return;
        const curIdx = autoSession.currentSeg ? autoSession.currentSeg.idx : 0;
        const nextIdx = curIdx + 1;
        const curDeckId = autoSession.currentSeg ? autoSession.currentSeg.deckId : activeMasterDeck;
        const otherId = curDeckId === 'a' ? 'b' : 'a';
        const otherDeck = decks[otherId];
        if (otherDeck.autoSeg) return; // Other deck is currently finishing overlap / committed
        if (otherDeck.downloading) return; // Never overwrite while a new track is downloading onto this deck
        if (cueDragState.active && cueDragState.deckId === otherId) return; // Never overwrite while dragging CUE bars

        const qTracks = (autoSession.queue && autoSession.queue.tracks) || [];
        const nextMeta = (autoSession.preloaded[nextIdx] && autoSession.preloaded[nextIdx].meta) || qTracks[nextIdx];
        if (!nextMeta || !nextMeta.title) return;

        let effIntro = nextMeta.intro_trim || 0;
        let effOutro = nextMeta.outro_start || 0;
        let effForced = !!nextMeta.forced;
        const ovMap = autoSession.pendingCueOverrides || {};
        const pend = nextMeta.path ? ovMap[nextMeta.path] : null;
        if (pend && Date.now() < pend.untilMs) {
            if (typeof pend.intro_trim === 'number') {
                if (Math.abs((nextMeta.intro_trim || 0) - pend.intro_trim) < 0.25) {
                    delete pend.intro_trim;
                } else {
                    effIntro = pend.intro_trim;
                    effForced = true;
                }
            }
            if (typeof pend.outro_start === 'number') {
                if (Math.abs((nextMeta.outro_start || 0) - pend.outro_start) < 0.25) {
                    delete pend.outro_start;
                } else {
                    effOutro = pend.outro_start;
                    effForced = true;
                }
            }
        } else if (pend) {
            delete ovMap[nextMeta.path];
        }

        // Clear any leftover manual AudioBuffer so getDeckDuration uses next track's full duration
        otherDeck.audioBuffer = null;
        otherDeck.manualOffset = 0;
        otherDeck.track = {
            path: nextMeta.path || '',
            title: nextMeta.title || 'Suivante',
            artist: nextMeta.artist || autoSession.folderLabel || 'Pixel Auto',
            folder: autoSession.folderLabel || '',
            bpm: nextMeta.bpm || 0,
            camelot: nextMeta.camelot || nextMeta.key || '',
            key: nextMeta.key || '',
            duration: nextMeta.duration || nextMeta.chunk_duration_sec || 0,
            intro_trim: effIntro,
            outro_start: effOutro,
            user_cue_in: effForced || !!nextMeta.pin_mix_in,
            forced: effForced,
            analyzed: true,
        };
        document.getElementById(`${otherId}-title`).textContent = otherDeck.track.title;
        document.getElementById(`${otherId}-artist`).textContent = otherDeck.track.artist;
        document.getElementById(`${otherId}-bpm`).textContent = otherDeck.track.bpm > 0 ? `${otherDeck.track.bpm.toFixed(1)} BPM` : '--.- BPM';
        document.getElementById(`${otherId}-key`).textContent = otherDeck.track.camelot || '--';
        setPlayBtnState(otherId, '▶ SUIVANTE', false);

        // Always display full-track waveform on preview deck so Mix-In / Mix-Out cues align accurately
        if (nextMeta.path && (autoSession.lastPreviewPath !== nextMeta.path || !(otherDeck.peaks && otherDeck.peaks.length))) {
            autoSession.lastPreviewPath = nextMeta.path;
            fetch(`/api/dj/waveform?path=${encodeURIComponent(nextMeta.path)}&buckets=2400`)
                .then(r => (r.ok ? r.json() : null))
                .then(wf => {
                    if (wf && wf.peaks && autoSession.active && !otherDeck.autoSeg && otherDeck.track && otherDeck.track.path === nextMeta.path) {
                        otherDeck.peaks = wf.peaks;
                    }
                })
                .catch(() => {});
        }
    }

    function applyAutoSegmentToDeck(seg) {
        const dId = seg.deckId;
        const otherId = dId === 'a' ? 'b' : 'a';
        const deck = decks[dId];
        const meta = seg.meta || {};
        const isSameTrack = !!(meta.path && deck.track && deck.track.path === meta.path);
        const preserveFullPeaks = !!(meta.handoff_sec > 0 && isSameTrack && deck.peaks && deck.peaks.length > 0);
        const dur = (meta.handoff_sec > 0 && meta.duration > 0)
            ? meta.duration
            : (seg.duration || meta.chunk_duration_sec || meta.duration || 0);

        deck.autoSeg = seg;
        deck.track = {
            path: meta.path || '',
            title: meta.title || `Mix #${seg.idx + 1}`,
            artist: meta.artist || autoSession.folderLabel || 'Pixel OpenAudio DJ',
            folder: autoSession.folderLabel || '',
            bpm: meta.bpm || 0,
            camelot: meta.camelot || meta.key || '',
            key: meta.key || '',
            duration: dur,
            intro_trim: preserveFullPeaks
                ? (meta.intro_trim || 0)
                : (typeof meta.chunk_intro_sec === 'number' ? meta.chunk_intro_sec : 0),
            outro_start: (seg.pinnedOutroSec > 0)
                ? Math.min(dur - 0.35, seg.pinnedOutroSec)
                : (preserveFullPeaks
                    ? Math.min(dur - 0.5, meta.outro_start || Math.max(0, dur - 12))
                    : ((meta.mix_cut_sec > 0 && meta.mix_cut_sec < dur - 0.3)
                        ? meta.mix_cut_sec
                        : Math.max(0, dur - 0.35))),
            forced: !!meta.forced,
            analyzed: true,
        };
        if (!preserveFullPeaks) {
            deck.peaks = seg.peaks || [];
        }
        deck.playing = true;

        document.getElementById(`${dId}-title`).textContent = deck.track.title;
        document.getElementById(`${dId}-artist`).textContent = deck.track.artist;
        document.getElementById(`${dId}-bpm`).textContent = deck.track.bpm > 0 ? `${deck.track.bpm.toFixed(1)} BPM` : '--.- BPM';
        document.getElementById(`${dId}-key`).textContent = deck.track.camelot || '--';
        setPlayBtnState(dId, '⏸ AUTO', true);
        document.getElementById(`${dId}-sync`).classList.add('synced');
        applyDeckInputNorm(dId);

        setPlayBtnState(otherId, '▶ SUIVANTE', false);

        // Keep both Auto-DJ deck xfGains unmuted (each segment's fadeGain handles silence/ramps) so transitions never hit a muted channel
        if (!autoSession.entryCrossfade && ctx) {
            for (const id of ['a', 'b']) {
                if (decks[id].nodes && decks[id].nodes.xfGain) {
                    decks[id].nodes.xfGain.gain.setValueAtTime(1.0, ctx.currentTime);
                }
            }
            const readout = document.getElementById('xf-level-readout');
            if (readout) readout.textContent = dId === 'a' ? 'A 100% · B 0%' : 'A 0% · B 100%';
            updateCueDeckGains(dId === 'a' ? 1 : 0, dId === 'b' ? 1 : 0);
        }
        activeMasterDeck = dId;
        updateMasterIndicator();
        if (recStartMs > 0) appendRecTracklist(deck.track);

        if (autoSession.sessionId && autoSession.lastReportedPos !== seg.idx) {
            autoSession.lastReportedPos = seg.idx;
            fetch(`/api/dj/auto_session/state?session=${encodeURIComponent(autoSession.sessionId)}&pos=${seg.idx}`)
                .then(r => (r.ok ? r.json() : null))
                .then(st => { if (st && st.queue) updateAutoQueue(st.queue); })
                .catch(() => {});
        }
        renderAutoQueueBar();
        applyAutoQueuePreview();
        renderLibraryRows();
    }

    function invalidatePreloadedFrom(fromIdx) {
        autoSession.fetchEpoch = (autoSession.fetchEpoch || 0) + 1;
        for (const k of Object.keys(autoSession.preloaded)) {
            if (parseInt(k, 10) >= fromIdx) delete autoSession.preloaded[k];
        }
        const now = ctx ? ctx.currentTime : 0;
        let removedFuture = false;
        autoSession.segments = autoSession.segments.filter(s => {
            if (s.idx >= fromIdx && (!ctx || now < (s.launchCtxTime ?? s.startCtxTime) - 0.04)) {
                cleanupAutoSegNode(s);
                removedFuture = true;
                return false;
            }
            return true;
        });
        if (removedFuture) {
            const lastSeg = autoSession.segments[autoSession.segments.length - 1];
            if (lastSeg) {
                autoSession.nextDeckId = lastSeg.deckId === 'a' ? 'b' : 'a';
                autoSession.nextStartCtxTime = lastSeg.endCtxTime;
            }
        }
        autoSession.nextFetchIdx = Math.min(autoSession.nextFetchIdx, fromIdx);
    }

    async function preloadAutoChunk(idx, audioUrl, meta, expectedGen = autoSession.gen, expectedEpoch = autoSession.fetchEpoch) {
        if (!autoSession.active || autoSession.gen !== expectedGen || autoSession.fetchEpoch !== expectedEpoch || !ctx) return null;
        const res = await fetch(audioUrl);
        if (!res.ok) throw new Error(`HTTP ${res.status}`);
        const rawBuf = await res.arrayBuffer();
        if (!autoSession.active || autoSession.gen !== expectedGen || autoSession.fetchEpoch !== expectedEpoch) return null;
        const audioBuf = await ctx.decodeAudioData(rawBuf);
        if (!autoSession.active || autoSession.gen !== expectedGen || autoSession.fetchEpoch !== expectedEpoch) return null;

        const peaks = computePeaksFromBuffer(audioBuf, 2400);
        const item = { idx, audioBuf, meta: meta || {}, peaks };
        autoSession.preloaded[idx] = item;
        applyAutoQueuePreview();
        renderAutoQueueBar();
        return item;
    }

    function commitAutoSegment(idx, exactStartCtxTime, opts = {}) {
        const pre = autoSession.preloaded[idx];
        if (!pre || !autoSession.active || !ctx) return null;
        delete autoSession.preloaded[idx];

        const now = ctx.currentTime;
        const startOffset = Math.max(0, Math.min(Math.max(0, pre.audioBuf.duration - 0.1), opts.offsetSec || 0));
        const launchCtx = opts.exactCtx
            ? Math.max(now + 0.02, exactStartCtxTime)
            : ((idx === 0 || exactStartCtxTime < now + 0.03) ? (now + 0.04) : exactStartCtxTime);
        const preMeta = pre.meta || {};
        const cutAnchor = (preMeta.mix_cut_sec > 0 && preMeta.mix_cut_sec < pre.audioBuf.duration - 0.5)
            ? preMeta.mix_cut_sec
            : pre.audioBuf.duration;
        const playDur = Math.max(0.1, cutAnchor - startOffset);
        const endCtx = launchCtx + playDur;
        const segStartCtx = launchCtx - startOffset;
        const deckId = opts.deckId || autoSession.nextDeckId;
        autoSession.nextDeckId = deckId === 'a' ? 'b' : 'a';
        autoSession.nextStartCtxTime = endCtx;

        if (idx > 0) {
            const prevSeg = autoSession.segments.find(s => s.idx === idx - 1);
            if (prevSeg && !prevSeg.stoppedScheduledAt && prevSeg.endCtxTime >= launchCtx - 0.25) {
                fadeOutAndStopAutoSeg(prevSeg, launchCtx, 0.035);
                prevSeg.stoppedScheduledAt = launchCtx;
            }
        }

        const deck = decks[deckId];
        if (!deck.nodes) initDeckAudio(deck);
        if (deck.nodes && deck.nodes.xfGain && (idx > 0 || !autoSession.entryCrossfade)) {
            const tPre = Math.max(now, launchCtx - 0.025);
            deck.nodes.xfGain.gain.cancelScheduledValues(now);
            deck.nodes.xfGain.gain.setValueAtTime(1.0, tPre);
        }
        const src = ctx.createBufferSource();
        src.buffer = pre.audioBuf;
        const fadeGain = ctx.createGain();
        const fadeInSec = (opts.fadeInSec !== undefined) ? Math.max(0, opts.fadeInSec) : (idx > 0 ? 0.035 : 0);
        const targetGain = (opts.targetGain !== undefined && Number.isFinite(opts.targetGain) && opts.targetGain > 0)
            ? Math.max(0.15, Math.min(4.0, opts.targetGain))
            : 1.0;
        if (fadeInSec > 0) {
            if (launchCtx > now + 0.002) {
                fadeGain.gain.setValueAtTime(0.0, now);
            }
            if (opts.linearFade || Math.abs(targetGain - 1.0) > 0.005) {
                fadeGain.gain.setValueAtTime(0.0, launchCtx);
                fadeGain.gain.linearRampToValueAtTime(targetGain, launchCtx + fadeInSec);
            } else {
                try {
                    fadeGain.gain.setValueCurveAtTime(EP_IN_CURVE, launchCtx, fadeInSec);
                } catch (_) {
                    fadeGain.gain.setValueAtTime(0.0, launchCtx);
                    fadeGain.gain.linearRampToValueAtTime(1.0, launchCtx + fadeInSec);
                }
            }
        } else {
            fadeGain.gain.setValueAtTime(targetGain, now);
        }
        src.connect(fadeGain);
        fadeGain.connect(deck.nodes.inputNormGain || deck.nodes.eqLow);
        src.start(launchCtx, startOffset);

        const seg = {
            idx,
            deckId,
            source: src,
            fadeGain,
            launchCtxTime: launchCtx,
            startCtxTime: segStartCtx,
            endCtxTime: endCtx,
            duration: pre.audioBuf.duration,
            meta: pre.meta || {},
            peaks: pre.peaks || [],
        };
        autoSession.segments.push(seg);
        if (idx === 0 && !autoSession.currentSeg) {
            autoSession.currentSeg = seg;
            applyAutoSegmentToDeck(seg);
            if (!autoSession.entryCrossfade) {
                document.getElementById('crossfader').value = deckId === 'a' ? '0' : '1';
            }
        }
        return seg;
    }

    async function pumpAutoSessionQueue(mySessionId, expectedGen) {
        let lastStatePollMs = 0;
        while (autoSession.active && autoSession.sessionId === mySessionId && autoSession.gen === expectedGen && !autoSession.done) {
            try {
                if (autoSession.mixNowInFlight) {
                    await sleep(400);
                    continue;
                }
                const curIdx = autoSession.currentSeg ? autoSession.currentSeg.idx : 0;
                const nowMs = Date.now();
                if (nowMs - lastStatePollMs > 2500) {
                    lastStatePollMs = nowMs;
                    const stRes = await fetch(`/api/dj/auto_session/state?session=${encodeURIComponent(mySessionId)}`);
                    if (!autoSession.active || autoSession.gen !== expectedGen) break;
                    if (stRes.ok) {
                        const stData = await stRes.json();
                        if (!autoSession.active || autoSession.gen !== expectedGen) break;
                        if (stData.queue) updateAutoQueue(stData.queue);
                        if (stData.done) autoSession.done = true;
                    }
                }

                // Keep at most 1 pre-decoded chunk ahead of current track so user overrides apply to next track cleanly
                const idx = autoSession.nextFetchIdx;
                if (idx > curIdx + 1 || autoSession.preloaded[idx]) {
                    await sleep(600);
                    continue;
                }
                const myEpoch = autoSession.fetchEpoch;

                const res = await fetch(`/api/dj/auto_session/chunk?session=${encodeURIComponent(mySessionId)}&idx=${idx}`);
                if (!autoSession.active || autoSession.sessionId !== mySessionId || autoSession.gen !== expectedGen || autoSession.fetchEpoch !== myEpoch) continue;
                if (!res.ok) {
                    await sleep(1200);
                    continue;
                }
                const data = await res.json();
                if (!autoSession.active || autoSession.gen !== expectedGen || autoSession.fetchEpoch !== myEpoch) continue;
                if (data.queue) updateAutoQueue(data.queue);
                if (data.ready && data.audio_url) {
                    const pre = await preloadAutoChunk(idx, data.audio_url, data.meta || {}, expectedGen, myEpoch);
                    if (pre && autoSession.gen === expectedGen && autoSession.fetchEpoch === myEpoch) {
                        autoSession.nextFetchIdx = idx + 1;
                    }
                } else if (data.done) {
                    autoSession.done = true;
                    break;
                } else {
                    await sleep(900);
                }
            } catch (err) {
                console.warn('Auto-DJ chunk poll warning:', err);
                await sleep(1200);
            }
        }
    }

    async function imposeAutoNextTrack(track) {
        if (!autoSession.active || !autoSession.sessionId || !track || !track.path) return;
        const curSeg = autoSession.currentSeg;
        const curIdx = curSeg ? curSeg.idx : 0;
        const curDeckId = curSeg ? curSeg.deckId : activeMasterDeck;
        const otherId = curDeckId === 'a' ? 'b' : 'a';
        const remaining = curSeg && ctx ? (curSeg.endCtxTime - ctx.currentTime) : 999;
        const targetIdx = remaining <= 16.0 ? (curIdx + 2) : (curIdx + 1);

        autoSession.imposedPath = track.path;
        // Clear uncommitted preloaded/scheduled future chunks at targetIdx so worker replacement gets fetched cleanly
        invalidatePreloadedFrom(targetIdx);

        // Immediate visual feedback on the opposite deck
        const otherDeck = decks[otherId];
        if (!otherDeck.autoSeg) {
            otherDeck.track = { ...track, forced: true };
            document.getElementById(`${otherId}-title`).textContent = track.title || 'Sans titre';
            document.getElementById(`${otherId}-artist`).textContent = track.artist || track.folder || '';
            document.getElementById(`${otherId}-bpm`).textContent = track.bpm > 0 ? `${track.bpm.toFixed(1)} BPM` : '--.- BPM';
            document.getElementById(`${otherId}-key`).textContent = track.camelot || '--';
            const alertEl = document.getElementById(`${otherId}-mix-alert`);
            alertEl.textContent = `⏳ PRÉPARATION PIXEL → ${track.title}...`;
            alertEl.className = 'mix-alert';
        }

        const transMode = document.getElementById('transition-mode').value || 'auto';
        const concierto = !!(document.getElementById('concierto-toggle') && document.getElementById('concierto-toggle').checked);
        const shortMix = !!(document.getElementById('short-mix-toggle') && document.getElementById('short-mix-toggle').checked);
        try {
            const res = await fetch('/api/dj/auto_session/queue', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({
                    session_id: autoSession.sessionId,
                    current_idx: targetIdx - 1,
                    track_path: track.path,
                    transition_type: transMode,
                    concierto,
                    short_mix: shortMix,
                }),
            });
            const data = await res.json();
            if (!res.ok) throw new Error(data.error || 'Échec mise en file');
            if (data.queue) updateAutoQueue(data.queue);
            autoSession.nextFetchIdx = Math.min(autoSession.nextFetchIdx, targetIdx);
        } catch (err) {
            alert(`Impossible d'imposer cette piste : ${err.message || err}`);
        }
    }

    async function switchAutoSessionFolder(folder) {
        if (!autoSession.active || !autoSession.sessionId) return;
        const curSeg = autoSession.currentSeg;
        const curIdx = curSeg ? curSeg.idx : 0;
        const remaining = curSeg && ctx ? (curSeg.endCtxTime - ctx.currentTime) : 999;
        const targetIdx = remaining <= 16.0 ? (curIdx + 2) : (curIdx + 1);
        const transMode = (document.getElementById('transition-mode') && document.getElementById('transition-mode').value) || 'auto';

        // Clear only uncommitted preloaded future chunks so active playback never stops or glitches
        invalidatePreloadedFrom(targetIdx);
        autoSession.imposedPath = '';
        autoSession.done = false;

        try {
            const res = await fetch('/api/dj/auto_session/folder', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({
                    session_id: autoSession.sessionId,
                    folder: folder || '__all__',
                    current_idx: targetIdx - 1,
                    transition_type: transMode,
                }),
            });
            const data = await res.json();
            if (!res.ok) throw new Error(data.error || 'Échec changement de répertoire dynamique');
            if (!autoSession.active) return;
            autoSession.folderLabel = data.folder_label || (folder === '__all__' ? 'Bibliothèque' : folder);
            autoSession.nextFetchIdx = Math.min(autoSession.nextFetchIdx, targetIdx);
            if (data.queue) updateAutoQueue(data.queue);
            renderAutoQueueBar();
            applyAutoQueuePreview();
            renderLibraryRows();
        } catch (err) {
            console.warn('Dynamic folder switch warning:', err);
        }
    }

    async function triggerPixelAutoMixNow(explicitTrackPath = '', pinnedCutSec = null, pinnedMixInSec = null, pinnedMixOutSec = null) {
        if (!autoSession.active || !autoSession.currentSeg || !ctx) return;
        const isPinned = (typeof pinnedCutSec === 'number' && !Number.isNaN(pinnedCutSec) && pinnedCutSec > 0);
        if (autoSession.mixNowInFlight) {
            if (isPinned || typeof pinnedMixInSec === 'number' || typeof pinnedMixOutSec === 'number') {
                autoSession.queuedPinnedCut = {
                    cutSec: isPinned ? pinnedCutSec : null,
                    mixInSec: typeof pinnedMixInSec === 'number' ? pinnedMixInSec : null,
                    mixOutSec: typeof pinnedMixOutSec === 'number' ? pinnedMixOutSec : null,
                    trackPath: explicitTrackPath || '',
                };
            }
            return;
        }

        const curSeg = autoSession.currentSeg;
        const now = ctx.currentTime;
        const elapsed = Math.max(0, now - curSeg.startCtxTime);
        const rem = curSeg.endCtxTime - now;

        if (!isPinned && typeof pinnedMixInSec !== 'number' && typeof pinnedMixOutSec !== 'number' && rem <= 3.5) {
            // Natural transition is already imminent (< 3.5s)
            const nextIdx = curSeg.idx + 1;
            if (!autoSession.segments.some(s => s.idx === nextIdx) && autoSession.preloaded[nextIdx]) {
                commitAutoSegment(nextIdx, curSeg.endCtxTime);
            }
            return;
        }

        const qTracks = (autoSession.queue && autoSession.queue.tracks) || [];
        const queuedNext = qTracks[curSeg.idx + 1];
        const targetPath = explicitTrackPath || autoSession.imposedPath || (queuedNext && queuedNext.path) || '';
        if (explicitTrackPath || autoSession.imposedPath) autoSession.imposedPath = '';

        const leadSec = Math.min(9.5, Math.max(5.5, rem - 1.5));
        const maxCut = Math.max(1.0, curSeg.duration - 4.4);
        const curMeta = curSeg.meta || {};
        let targetChunkCut = pinnedCutSec;
        if (isPinned && curMeta.handoff_sec > 0) {
            const hRate = curMeta.handoff_rate > 0 ? curMeta.handoff_rate : 1.0;
            targetChunkCut = (pinnedCutSec - curMeta.handoff_sec) / hRate;
        }
        const cutSec = isPinned
            ? Math.max(elapsed + 3.2, Math.min(maxCut, targetChunkCut))
            : Math.max(0.8, Math.min(maxCut, elapsed + leadSec));
        const transMode = (document.getElementById('transition-mode') && document.getElementById('transition-mode').value) || 'auto';
        const concierto = !!(document.getElementById('concierto-toggle') && document.getElementById('concierto-toggle').checked);
        const shortMix = !!(document.getElementById('short-mix-toggle') && document.getElementById('short-mix-toggle').checked);

        autoSession.mixNowInFlight = true;
        autoSession.mixNowPinned = isPinned;
        autoSession.mixNowCountdownTo = curSeg.startCtxTime + cutSec;
        const mixBtn = document.getElementById('mix-now-btn');
        const qMixBtn = document.getElementById('queue-mix-now-btn');
        if (!isPinned) {
            if (mixBtn) mixBtn.disabled = true;
            if (qMixBtn) qMixBtn.disabled = true;
        }

        // Clear unstarted future segments & rescue curSeg BEFORE async HTTP fetch so curSeg never cuts early while worker renders
        invalidatePreloadedFrom(curSeg.idx + 1);
        const curDeckPre = decks[curSeg.deckId];
        if ((curSeg.stoppedScheduledAt || (curSeg.source && curSeg.source._stopCalled)) && curSeg.source && curSeg.source.buffer && curDeckPre && curDeckPre.nodes) {
            const tSwap = now + 0.025;
            const offBuf = Math.max(0, tSwap - curSeg.startCtxTime);
            if (offBuf < curSeg.source.buffer.duration - 0.5) {
                const prevSrc = curSeg.source;
                const prevGain = curSeg.fadeGain;
                const prevTimer = curSeg.stopTimerId;
                if (prevTimer) { clearTimeout(prevTimer); curSeg.stopTimerId = null; }
                const replSrc = ctx.createBufferSource();
                replSrc.buffer = prevSrc.buffer;
                const replGain = ctx.createGain();
                replGain.gain.setValueAtTime(0.0, now);
                replGain.gain.setValueAtTime(0.0, tSwap);
                replGain.gain.linearRampToValueAtTime(1.0, tSwap + 0.025);
                replSrc.connect(replGain);
                replGain.connect(curDeckPre.nodes.inputNormGain || curDeckPre.nodes.eqLow);
                replSrc.start(tSwap, offBuf);
                curSeg.source = replSrc;
                curSeg.fadeGain = replGain;
                curSeg.endCtxTime = curSeg.startCtxTime + replSrc.buffer.duration;
                curSeg.stoppedScheduledAt = 0;
                fadeOutAndStopAutoSeg({ source: prevSrc, fadeGain: prevGain }, tSwap, 0.025);
            }
        }

        try {
            const res = await fetch('/api/dj/auto_session/mix_now', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({
                    session_id: autoSession.sessionId,
                    current_idx: curSeg.idx,
                    cut_sec: cutSec,
                    base_elapsed: elapsed,
                    chunk_duration: curSeg.duration,
                    track_path: targetPath,
                    transition_type: transMode,
                    concierto,
                    short_mix: shortMix,
                    pin_cut: isPinned,
                    ...(typeof pinnedMixInSec === 'number' && !Number.isNaN(pinnedMixInSec) && pinnedMixInSec >= 0 ? { mix_in_sec: pinnedMixInSec } : {}),
                    ...(typeof pinnedMixOutSec === 'number' && !Number.isNaN(pinnedMixOutSec) && pinnedMixOutSec > 0 ? { mix_out_sec: pinnedMixOutSec } : {}),
                }),
            });
            const data = await res.json();
            if (!res.ok || data.status !== 'ok') {
                throw new Error(data.error || 'Échec du mix immédiat OpenAudio');
            }
            if (!autoSession.active) return;
            if (data.queue) updateAutoQueue(data.queue);

            const audioRes = await fetch(data.audio_url);
            if (!audioRes.ok) throw new Error(`HTTP ${audioRes.status}`);
            const rawBuf = await audioRes.arrayBuffer();
            const newBuf = await ctx.decodeAudioData(rawBuf);
            if (!autoSession.active) return;

            const peaks = computePeaksFromBuffer(newBuf, 2400);
            const appliedCut = data.cut_sec || cutSec;
            const idealHandoffCtx = curSeg.startCtxTime + appliedCut;
            const tNow = ctx.currentTime;
            const handoffCtx = Math.max(tNow + 0.05, idealHandoffCtx);
            let overshoot = Math.max(0, handoffCtx - idealHandoffCtx);
            if (overshoot >= newBuf.duration - 2.0) overshoot = 0;

            const appliedOutroDisplay = (curMeta.handoff_sec > 0)
                ? (curMeta.handoff_sec + appliedCut * (curMeta.handoff_rate > 0 ? curMeta.handoff_rate : 1.0))
                : appliedCut;
            curSeg.pinnedOutroSec = appliedOutroDisplay;
            const curDeck = decks[curSeg.deckId];
            if (curDeck && curDeck.track && curDeck.autoSeg === curSeg) {
                curDeck.track.outro_start = appliedOutroDisplay;
            }

            // If an earlier pin/mix or lazy-commit had scheduled stop() on curSeg, swap to fresh un-stopped source seamlessly
            if ((curSeg.stoppedScheduledAt || (curSeg.source && curSeg.source._stopCalled)) && curSeg.source && curSeg.source.buffer) {
                const tSwap = tNow + 0.025;
                const offBuf = Math.max(0, tSwap - curSeg.startCtxTime);
                if (offBuf < curSeg.source.buffer.duration - 0.25 && curDeck && curDeck.nodes) {
                    const prevSrc = curSeg.source;
                    const prevGain = curSeg.fadeGain;
                    const prevTimer = curSeg.stopTimerId;
                    if (prevTimer) { clearTimeout(prevTimer); curSeg.stopTimerId = null; }

                    const replSrc = ctx.createBufferSource();
                    replSrc.buffer = prevSrc.buffer;
                    const replGain = ctx.createGain();
                    replGain.gain.setValueAtTime(0.0, tNow);
                    replGain.gain.setValueAtTime(0.0, tSwap);
                    replGain.gain.linearRampToValueAtTime(1.0, tSwap + 0.025);
                    replSrc.connect(replGain);
                    replGain.connect(curDeck.nodes.inputNormGain || curDeck.nodes.eqLow);
                    replSrc.start(tSwap, offBuf);

                    curSeg.source = replSrc;
                    curSeg.fadeGain = replGain;
                    curSeg.endCtxTime = curSeg.startCtxTime + replSrc.buffer.duration;
                    curSeg.stoppedScheduledAt = 0;

                    fadeOutAndStopAutoSeg({ source: prevSrc, fadeGain: prevGain }, tSwap, 0.025);
                }
            }

            // Stop any future scheduled segments & smoothly fade out active audio at exact handoffCtx
            autoSession.segments = autoSession.segments.filter(s => {
                if (s.idx > curSeg.idx) {
                    if (tNow >= (s.launchCtxTime ?? s.startCtxTime)) {
                        fadeOutAndStopAutoSeg(s, handoffCtx, 0.08);
                    } else {
                        cleanupAutoSegNode(s);
                    }
                    return false;
                }
                return true;
            });
            if (curSeg.endCtxTime > handoffCtx || !curSeg.stoppedScheduledAt) {
                fadeOutAndStopAutoSeg(curSeg, handoffCtx, 0.055);
                curSeg.stoppedScheduledAt = handoffCtx;
                curSeg.endCtxTime = handoffCtx;
            }

            const nextDeckId = curSeg.deckId === 'a' ? 'b' : 'a';
            autoSession.nextDeckId = curSeg.deckId;
            const newMeta = data.meta || {};
            const cutAnchorNew = (newMeta.mix_cut_sec > 0 && newMeta.mix_cut_sec < newBuf.duration - 0.5)
                ? newMeta.mix_cut_sec
                : newBuf.duration;
            const playDur = Math.max(0.1, cutAnchorNew - overshoot);
            const segStartCtx = handoffCtx - overshoot;
            const segEndCtx = handoffCtx + playDur;
            autoSession.nextStartCtxTime = segEndCtx;
            autoSession.nextFetchIdx = data.next_idx + 1;
            autoSession.done = false;

            const nextDeck = decks[nextDeckId];
            if (!nextDeck.nodes) initDeckAudio(nextDeck);
            if (nextDeck.nodes && nextDeck.nodes.xfGain) {
                const tPre = Math.max(tNow, handoffCtx - 0.025);
                nextDeck.nodes.xfGain.gain.cancelScheduledValues(tNow);
                nextDeck.nodes.xfGain.gain.setValueAtTime(1.0, tPre);
            }
            const src = ctx.createBufferSource();
            src.buffer = newBuf;
            const fadeGain = ctx.createGain();
            if (handoffCtx > tNow + 0.002) {
                fadeGain.gain.setValueAtTime(0.0, tNow);
            }
            try {
                fadeGain.gain.setValueCurveAtTime(EP_IN_CURVE, handoffCtx, 0.055);
            } catch (_) {
                fadeGain.gain.setValueAtTime(0.0, handoffCtx);
                fadeGain.gain.linearRampToValueAtTime(1.0, handoffCtx + 0.055);
            }
            src.connect(fadeGain);
            fadeGain.connect(nextDeck.nodes.inputNormGain || nextDeck.nodes.eqLow);
            src.start(handoffCtx, overshoot);

            autoSession.segments.push({
                idx: data.next_idx,
                deckId: nextDeckId,
                source: src,
                fadeGain,
                launchCtxTime: handoffCtx,
                startCtxTime: segStartCtx,
                endCtxTime: segEndCtx,
                duration: newBuf.duration,
                meta: data.meta || {},
                peaks,
            });
            autoSession.mixNowCountdownTo = handoffCtx;
            if (!isPinned) {
                while (autoSession.active && ctx && ctx.currentTime < handoffCtx) {
                    await sleep(50);
                }
            }
        } catch (err) {
            alert(`Mix immédiat impossible : ${err.message || err}`);
            autoSession.mixNowCountdownTo = 0;
            autoSession.mixNowPinned = false;
        } finally {
            autoSession.mixNowInFlight = false;
            if (!isPinned) {
                autoSession.mixNowCountdownTo = 0;
                autoSession.mixNowPinned = false;
            }
            if (mixBtn) mixBtn.disabled = false;
            if (qMixBtn) qMixBtn.disabled = false;
            if (autoSession.queuedPinnedCut !== null && autoSession.active) {
                const q = autoSession.queuedPinnedCut;
                autoSession.queuedPinnedCut = null;
                if (typeof q === 'object') {
                    setTimeout(() => triggerPixelAutoMixNow(q.trackPath || '', q.cutSec, q.mixInSec, q.mixOutSec), 20);
                } else {
                    setTimeout(() => triggerPixelAutoMixNow('', q), 20);
                }
            }
        }
    }

    function cleanupAutoSegNode(seg) {
        if (!seg) return;
        if (seg.stopTimerId) {
            clearTimeout(seg.stopTimerId);
            seg.stopTimerId = null;
        }
        try { if (seg.source) seg.source.onended = null; } catch (_) {}
        try { if (seg.source && !seg.source._stopCalled) { seg.source._stopCalled = true; seg.source.stop(); } } catch (_) {}
        try { if (seg.source) seg.source.disconnect(); } catch (_) {}
        if (seg.fadeGain) { try { seg.fadeGain.disconnect(); } catch (_) {} }
    }

    function fadeOutAndStopAutoSeg(seg, atCtxTime, fadeSec = 0.12, linearFade = false) {
        if (!seg || !ctx) {
            cleanupAutoSegNode(seg);
            return;
        }
        if (seg.stopTimerId) {
            clearTimeout(seg.stopTimerId);
            seg.stopTimerId = null;
        }
        const targetSrc = seg.source;
        const targetGain = seg.fadeGain;
        if (!targetSrc) return;

        const now = ctx.currentTime;
        const t = Math.max(now + 0.005, atCtxTime || now + 0.01);
        if (targetGain) {
            try {
                const curG = Math.max(0.001, targetGain.gain.value || 1.0);
                targetGain.gain.cancelScheduledValues(now);
                targetGain.gain.setValueAtTime(curG, now);
                if (linearFade || Math.abs(curG - 1.0) > 0.01) {
                    targetGain.gain.setValueAtTime(curG, t);
                    targetGain.gain.linearRampToValueAtTime(0.0, t + fadeSec);
                } else {
                    try {
                        targetGain.gain.setValueCurveAtTime(EP_OUT_CURVE, t, fadeSec);
                    } catch (_) {
                        targetGain.gain.setValueAtTime(1.0, t);
                        targetGain.gain.linearRampToValueAtTime(0.0, t + fadeSec);
                    }
                }
            } catch (_) {}
        }
        if (!targetSrc._stopCalled) {
            try {
                targetSrc._stopCalled = true;
                targetSrc.stop(t + fadeSec + 0.03);
            } catch (_) {}
        }
        const waitMs = Math.max(150, Math.ceil((t + fadeSec - now + 0.25) * 1000));
        seg.stopTimerId = setTimeout(() => {
            if (seg.stopTimerId) seg.stopTimerId = null;
            try { targetSrc.disconnect(); } catch (_) {}
            if (targetGain) { try { targetGain.disconnect(); } catch (_) {} }
        }, waitMs);
    }

    function resetAutoSessionAudio(keepSeg = null) {
        if (autoSession.handoffOutSeg && autoSession.handoffOutSeg !== keepSeg) {
            cleanupAutoSegNode(autoSession.handoffOutSeg);
        }
        autoSession.handoffOutSeg = keepSeg || null;
        autoSession.fetchEpoch = (autoSession.fetchEpoch || 0) + 1;

        for (const seg of autoSession.segments) {
            if (seg === keepSeg) continue;
            cleanupAutoSegNode(seg);
        }
        autoSession.segments = [];
        autoSession.currentSeg = null;
        autoSession.entryCrossfade = null;
        autoSession.preloaded = {};
        autoSession.imposedPath = '';
        autoSession.lastPreviewPath = '';
        autoSession.lastReportedPos = -1;
        autoSession.pendingCueOverrides = {};
        autoSession.mixNowInFlight = false;
        autoSession.mixNowCountdownTo = 0;
        autoSession.mixNowPinned = false;
        autoSession.queuedPinnedCut = null;

        for (const id of ['a', 'b']) {
            const d = decks[id];
            d.autoSeg = null;
            const keepLiveManual = !!(d.manualPlay || !d.audio.paused);
            if (!keepLiveManual) {
                d.playing = false;
                d.syncLockMsg = '';
                d.syncLockUntil = 0;
                if (d.nodes && ctx) {
                    const now = ctx.currentTime;
                    d.nodes.sweepFilter.type = 'highpass';
                    d.nodes.sweepFilter.frequency.setValueAtTime(20, now);
                    d.nodes.sweepFilter.Q.setValueAtTime(1.4, now);
                    d.nodes.echoSend.gain.cancelScheduledValues(now);
                    d.nodes.echoFb.gain.cancelScheduledValues(now);
                    d.nodes.echoWet.gain.cancelScheduledValues(now);
                    d.nodes.echoSend.gain.setValueAtTime(0, now);
                    d.nodes.echoFb.gain.setValueAtTime(0, now);
                    d.nodes.echoWet.gain.setValueAtTime(0, now);
                    d.nodes.echoChannelGain.gain.setValueAtTime(1.0, now);
                    d.nodes.echoMasterBypass.gain.setValueAtTime(0.0, now);
                    d.nodes.flWet.gain.setValueAtTime(0, now);
                    d.nodes.eqLow.gain.setValueAtTime(0, now);
                    d.nodes.eqMid.gain.setValueAtTime(0, now);
                    d.nodes.eqHigh.gain.setValueAtTime(0, now);
                }
                setPlayBtnState(id, '▶ PLAY', false);
                const alertEl = document.getElementById(`${id}-mix-alert`);
                if (alertEl) alertEl.textContent = '';
            }
        }
        const mixBtn = document.getElementById('mix-now-btn');
        const qMixBtn = document.getElementById('queue-mix-now-btn');
        if (mixBtn) mixBtn.disabled = false;
        if (qMixBtn) qMixBtn.disabled = false;
    }

    // Sample-accurate cross-correlation + instantaneous RMS level matching for invisible Auto-DJ <-> Manual handoff.
    function alignBuffersForSeamlessHandoff(refBuf, refSec, targetBuf, approxTargetSec, refRate = 1.0, targetRate = 1.0) {
        const fallback = { matchedSec: approxTargetSec, gainRatio: 1.0, corr: 0.0 };
        if (!refBuf || !targetBuf || !refBuf.length || !targetBuf.length) return fallback;
        try {
            const refCh0 = refBuf.getChannelData(0);
            const refCh1 = refBuf.numberOfChannels > 1 ? refBuf.getChannelData(1) : null;
            const tgtCh0 = targetBuf.getChannelData(0);
            const tgtCh1 = targetBuf.numberOfChannels > 1 ? targetBuf.getChannelData(1) : null;

            const winSec = 0.16;      // 160ms analysis window
            const searchSec = 0.35;   // +-350ms search window (absorbs MP3 priming / cue / stretch drift)
            const effRate = (refRate > 0 ? refRate : 1.0);
            const tgtR = (targetRate > 0 ? targetRate : 1.0);

            // Sample both buffers at a common real-time timeline (5512.5 Hz -> ~882 samples for 160ms, <1.5ms CPU)
            const evalSr = 5512.5;
            const nWin = Math.floor(winSec * evalSr);
            if (nWin < 64) return fallback;

            const refSamples = new Float32Array(nWin);
            let refEnergy = 0;
            for (let i = 0; i < nWin; i++) {
                const tRef = refSec + (i / evalSr) * effRate;
                const idx = Math.floor(tRef * refBuf.sampleRate);
                if (idx < 0 || idx >= refCh0.length) return fallback;
                const v = refCh1 ? 0.5 * (refCh0[idx] + refCh1[idx]) : refCh0[idx];
                refSamples[i] = v;
                refEnergy += v * v;
            }
            if (refEnergy < 1e-6) return fallback;

            const evalAtLag = (lagRealSec) => {
                let dot = 0;
                let tgtEnergy = 0;
                const baseTgt = approxTargetSec + lagRealSec * tgtR;
                for (let i = 0; i < nWin; i++) {
                    const tTgt = baseTgt + (i / evalSr) * tgtR;
                    const idx = Math.floor(tTgt * targetBuf.sampleRate);
                    if (idx < 0 || idx >= tgtCh0.length) return { corr: -1, tgtEnergy: 0 };
                    const v = tgtCh1 ? 0.5 * (tgtCh0[idx] + tgtCh1[idx]) : tgtCh0[idx];
                    dot += refSamples[i] * v;
                    tgtEnergy += v * v;
                }
                if (tgtEnergy < 1e-6) return { corr: -1, tgtEnergy: 0 };
                return { corr: dot / Math.sqrt(refEnergy * tgtEnergy), tgtEnergy };
            };

            // Coarse search (step = 4 samples @ 5512.5 Hz ~= 0.72 ms)
            const maxLagSteps = Math.floor(searchSec * evalSr);
            let bestLagSteps = 0;
            let bestCorr = -2;
            let bestTgtEnergy = refEnergy;
            for (let s = -maxLagSteps; s <= maxLagSteps; s += 4) {
                const r = evalAtLag(s / evalSr);
                if (r.corr > bestCorr) {
                    bestCorr = r.corr;
                    bestLagSteps = s;
                    bestTgtEnergy = r.tgtEnergy;
                }
            }
            // Fine search around best coarse lag (1-sample resolution ~= 0.18 ms)
            const fineStart = bestLagSteps - 6;
            const fineEnd = bestLagSteps + 6;
            for (let s = fineStart; s <= fineEnd; s++) {
                const r = evalAtLag(s / evalSr);
                if (r.corr > bestCorr) {
                    bestCorr = r.corr;
                    bestLagSteps = s;
                    bestTgtEnergy = r.tgtEnergy;
                }
            }

            if (bestCorr < 0.35) {
                return { matchedSec: approxTargetSec, gainRatio: 1.0, corr: bestCorr };
            }

            const matchedSec = Math.max(0, Math.min(targetBuf.duration - 0.1, approxTargetSec + (bestLagSteps / evalSr) * tgtR));
            const rawRatio = Math.sqrt(refEnergy / Math.max(1e-8, bestTgtEnergy));
            const gainRatio = Math.max(0.25, Math.min(4.0, rawRatio));
            return { matchedSec, gainRatio, corr: bestCorr };
        } catch (_) {
            return fallback;
        }
    }

    async function handoffAutoToManual(keepSeg, savedTrack) {
        if (!keepSeg || !savedTrack || !savedTrack.path || !ctx) {
            cleanupAutoSegNode(keepSeg);
            if (autoSession.handoffOutSeg === keepSeg) autoSession.handoffOutSeg = null;
            return;
        }
        const dId = keepSeg.deckId;
        const deck = decks[dId];
        const genAtStart = autoSession.gen;
        try {
            const buf = deck && deck.decodePromise ? await deck.decodePromise : (deck ? deck.audioBuffer : null);
            if (!buf || autoSession.active || autoSession.starting || autoSession.gen !== genAtStart ||
                autoSession.handoffOutSeg !== keepSeg || !deck.track || deck.track.path !== savedTrack.path ||
                deck.manualPlay) {
                cleanupAutoSegNode(keepSeg);
                if (autoSession.handoffOutSeg === keepSeg) autoSession.handoffOutSeg = null;
                return;
            }
            const m = keepSeg.meta || {};
            const hRate = (m.handoff_rate && m.handoff_rate > 0)
                ? m.handoff_rate
                : ((m.bpm > 0 && savedTrack.bpm > 0) ? (m.bpm / savedTrack.bpm) : 1.0);
            const clampedRate = Math.max(0.80, Math.min(1.20, hRate));
            const baseSec = (keepSeg.idx === 0) ? (m.handoff_sec || 0) : Math.max(0, m.intro_trim || 0);
            const swapAt = ctx.currentTime + 0.045;
            const remainingSeg = keepSeg.endCtxTime - swapAt;
            const elapsedInSeg = Math.max(0, swapAt - keepSeg.startCtxTime);
            const approxTargetPos = Math.max(0, Math.min(Math.max(0, buf.duration - 0.5), baseSec + elapsedInSeg * clampedRate));

            // Sample-accurate alignment & exact instantaneous loudness match between OpenAudio chunk and raw manual buffer
            const segBuf = keepSeg.source ? keepSeg.source.buffer : null;
            const align = alignBuffersForSeamlessHandoff(segBuf, elapsedInSeg, buf, approxTargetPos, 1.0, clampedRate);
            const targetPos = align.matchedSec;

            // Compute exact gain ratio so manual source enters at the EXACT same dB level as keepSeg
            const autoNormGain = (deck.nodes && deck.nodes.inputNormGain) ? Math.max(0.05, deck.nodes.inputNormGain.gain.value || 1.0) : 1.0;
            const manualNormTarget = (() => {
                const prevHandoff = autoSession.handoffOutSeg;
                autoSession.handoffOutSeg = null;
                const res = computeDeckInputNormGain(deck);
                autoSession.handoffOutSeg = prevHandoff;
                return Math.max(0.05, res.gain);
            })();
            const matchedGain = (align.corr >= 0.35) ? align.gainRatio : (manualNormTarget / autoNormGain);
            const fadeSec = (align.corr >= 0.35) ? 0.032 : 0.065;

            setDeckPlaybackRate(dId, clampedRate);
            deck.manualOffset = targetPos;
            if (remainingSeg > 0.2) {
                startManualAudioSource(dId, targetPos, swapAt, fadeSec, matchedGain);
                fadeOutAndStopAutoSeg(keepSeg, swapAt, fadeSec, true);
                activeMasterDeck = dId;
                updateMasterIndicator();

                // After keepSeg is completely silent, smoothly absorb matchedGain into inputNormGain with ZERO dB step
                const mpRef = deck.manualPlay;
                const settleAt = swapAt + fadeSec + 0.03;
                if (deck.nodes && deck.nodes.inputNormGain && mpRef && mpRef.fadeGain) {
                    const effectiveStartNorm = Math.max(0.05, Math.min(4.0, autoNormGain * matchedGain));
                    deck.nodes.inputNormGain.gain.cancelScheduledValues(settleAt);
                    deck.nodes.inputNormGain.gain.setValueAtTime(autoNormGain, settleAt);
                    deck.nodes.inputNormGain.gain.linearRampToValueAtTime(effectiveStartNorm, settleAt + 0.08);
                    // Gentle 1.4s imperceptible glide to manual target normalization if slightly different
                    deck.nodes.inputNormGain.gain.linearRampToValueAtTime(manualNormTarget, settleAt + 1.48);

                    mpRef.fadeGain.gain.setValueAtTime(matchedGain, settleAt);
                    mpRef.fadeGain.gain.linearRampToValueAtTime(1.0, settleAt + 0.08);
                }
            } else {
                cleanupAutoSegNode(keepSeg);
            }
            if (autoSession.handoffOutSeg === keepSeg) autoSession.handoffOutSeg = null;
            // Refresh norm badge without jolting scheduled gain ramp
            const badge = document.getElementById(`${dId}-norm`);
            if (badge) {
                const res = computeDeckInputNormGain(deck);
                if (res.active) {
                    const sign = res.db >= 0 ? '+' : '';
                    badge.textContent = `${sign}${res.db.toFixed(1)} dB`;
                }
            }
        } catch (_) {
            cleanupAutoSegNode(keepSeg);
            if (autoSession.handoffOutSeg === keepSeg) autoSession.handoffOutSeg = null;
        }
    }

    async function stopPixelAutoSession(notifyBackend = true, restoreManualDecks = true) {
        autoSession.gen += 1;
        const wasActive = autoSession.active;
        const sid = autoSession.sessionId;
        const keepSeg = (restoreManualDecks && wasActive && autoSession.currentSeg && ctx && autoSession.currentSeg.endCtxTime > ctx.currentTime + 0.35)
            ? autoSession.currentSeg
            : null;
        const savedTracks = {
            a: decks.a.track && decks.a.track.path ? { ...decks.a.track } : null,
            b: decks.b.track && decks.b.track.path ? { ...decks.b.track } : null,
        };
        const manualWasLive = !wasActive && (isDeckPlaying(decks.a) || isDeckPlaying(decks.b));

        autoDJ = false;
        autoSession.active = false;
        autoSession.starting = false;
        autoSession.sessionId = '';
        autoSession.queue = { rendered_max_idx: 0, discoteque: false, tracks: [] };
        autoSession.done = true;
        resetAutoSessionAudio(keepSeg);
        renderAutoQueueBar();

        const btn = document.getElementById('auto-dj-btn');
        const label = document.getElementById('auto-dj-label');
        if (btn) btn.classList.remove('active');
        if (label) label.textContent = 'AUTO-DJ : OFF';
        const transSel = document.getElementById('transition-mode');
        if (transSel && manualTransitionPref && Array.from(transSel.options).some(o => o.value === manualTransitionPref)) {
            transSel.value = manualTransitionPref;
        }
        syncModeButtons();

        if (ctx) {
            const xfEl = document.getElementById('crossfader');
            if (keepSeg && xfEl) {
                // Keep playing Auto-DJ deck at 100% (0.0 dB) instead of dropping -3 dB if crossfader was centered
                const alignedXf = keepSeg.deckId === 'b' ? '1' : '0';
                xfEl.value = alignedXf;
                updateCrossfaderGain(alignedXf);
            } else if (xfEl) {
                updateCrossfaderGain(xfEl.value);
            }
        }

        if (notifyBackend && sid) {
            fetch('/api/dj/auto_session/stop', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({ session_id: sid }),
            }).catch(() => {});
        }

        // Hydrate real manual audio buffers & beat grids; seamlessly crossfade active auto chunk into manual playback
        if (restoreManualDecks && wasActive && !manualWasLive) {
            for (const id of ['a', 'b']) {
                const tr = savedTracks[id];
                if (tr && tr.path && !isDeckPlaying(decks[id])) {
                    loadTrackToDeck(id, tr, true);
                }
            }
            if (keepSeg && savedTracks[keepSeg.deckId]) {
                handoffAutoToManual(keepSeg, savedTracks[keepSeg.deckId]);
            }
        } else if (keepSeg) {
            cleanupAutoSegNode(keepSeg);
            if (autoSession.handoffOutSeg === keepSeg) autoSession.handoffOutSeg = null;
        }
        drawDualScrollingWaveform();
        renderLibraryRows();
    }

    async function startPixelAutoSession() {
        if (autoSession.starting) return;
        ensureAudioContext();
        if (ctx && ctx.state === 'suspended') await ctx.resume();

        const myGen = ++autoSession.gen;
        const prevSid = autoSession.sessionId;
        const wasAlreadyAuto = !!(autoDJ || autoSession.active);
        const transSel = document.getElementById('transition-mode');
        if (!wasAlreadyAuto && transSel) {
            manualTransitionPref = transSel.value || manualTransitionPref;
            localStorage.setItem('pixel_dj_manual_trans', manualTransitionPref);
            transSel.value = 'auto';
        }

        // Detect live playing manual deck BEFORE cancelling anything so transition Manual -> Auto-DJ is gapless.
        // Also handle the brief window where Auto->Manual handoffOutSeg is still playing while manual decoding finishes.
        let liveDeck = null;
        const keepHandoffSeg = (autoSession.handoffOutSeg && ctx && autoSession.handoffOutSeg.endCtxTime > ctx.currentTime + 0.5)
            ? autoSession.handoffOutSeg
            : null;
        const masterCand = decks[activeMasterDeck];
        if (masterCand && !masterCand.autoSeg && (masterCand.manualPlay || !masterCand.audio.paused) && masterCand.track && masterCand.track.path) {
            liveDeck = masterCand;
        } else {
            for (const id of ['a', 'b']) {
                const d = decks[id];
                if (d && !d.autoSeg && (d.manualPlay || !d.audio.paused) && d.track && d.track.path) {
                    liveDeck = d;
                    break;
                }
            }
        }

        let handoffPath = '';
        let handoffSec = 0;
        let handoffRate = 1.0;
        let handoffCtxTarget = 0;
        if (liveDeck && liveDeck.audioBuffer && liveDeck.manualPlay && ctx) {
            const anchorCtx = ctx.currentTime;
            const curPos = getDeckPositionAtCtx(liveDeck, anchorCtx);
            const rate = getDeckRate(liveDeck);
            const dur = getDeckDuration(liveDeck);
            const remWallSec = dur > 0 ? Math.max(0, (dur - curPos) / Math.max(0.5, rate)) : 120;
            const leadSec = remWallSec >= 24.0 ? Math.min(8.5, Math.max(4.5, remWallSec - 19.5)) : 0;
            handoffRate = rate;
            if (leadSec > 0) {
                handoffPath = liveDeck.track.path;
                handoffCtxTarget = anchorCtx + leadSec;
                handoffSec = curPos + leadSec * rate;
            }
        } else if (liveDeck && liveDeck.track && liveDeck.track.path && liveDeck.audio && !liveDeck.audio.paused) {
            const curPos = Number(liveDeck.audio.currentTime || 0);
            const rate = getDeckRate(liveDeck);
            const dur = getDeckDuration(liveDeck);
            const remWallSec = dur > 0 ? Math.max(0, (dur - curPos) / Math.max(0.5, rate)) : 120;
            handoffRate = rate;
            if (remWallSec >= 24.0 && curPos > 0.5) {
                const leadSec = Math.min(8.5, Math.max(4.5, remWallSec - 19.5));
                handoffPath = liveDeck.track.path;
                handoffCtxTarget = ctx ? (ctx.currentTime + leadSec) : 0;
                handoffSec = curPos + leadSec * rate;
            }
        }

        mixInFlight = false;
        autoTransitionInFlight = false;
        for (const id of ['a', 'b']) {
            if (!liveDeck || (decks[id] !== liveDeck && !decks[id].manualPlay && decks[id].audio.paused)) {
                decks[id].loadGen = (decks[id].loadGen || 0) + 1;
                stopManualAudioSource(id, false);
            }
        }

        autoSession.active = false;
        autoSession.sessionId = '';
        autoSession.queue = { rendered_max_idx: 0, discoteque: false, tracks: [] };
        autoSession.done = true;
        resetAutoSessionAudio(keepHandoffSeg);

        autoDJ = true;
        autoSession.starting = true;
        queuePanelVisible = true;
        const btn = document.getElementById('auto-dj-btn');
        const label = document.getElementById('auto-dj-label');
        btn.classList.add('active');
        label.textContent = liveDeck ? 'AUTO-DJ : CALAGE...' : 'AUTO-DJ : INIT...';
        syncModeButtons();
        renderAutoQueueBar();

        if (prevSid) {
            fetch('/api/dj/auto_session/stop', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({ session_id: prevSid }),
            }).catch(() => {});
        }

        const folder = document.getElementById('folder-select').value;
        const transMode = document.getElementById('transition-mode').value || 'auto';
        const concierto = !!(document.getElementById('concierto-toggle') && document.getElementById('concierto-toggle').checked);
        const shortMix = !!(document.getElementById('short-mix-toggle') && document.getElementById('short-mix-toggle').checked);
        const masterDeck = liveDeck || decks[activeMasterDeck];
        const masterTrack = masterDeck && masterDeck.track;
        let startTrack = '';
        if (masterTrack && masterTrack.path && (folder === '__all__' || !folder || masterTrack.folder === folder)) {
            startTrack = masterTrack.path;
        }
        let startMixInSec = null;
        if (!liveDeck && startTrack && masterTrack) {
            if (masterTrack.userCueIn || masterTrack.user_cue_in) {
                startMixInSec = Math.max(0, Number(masterTrack.intro_trim || 0));
            } else if (masterDeck && masterDeck.manualOffset >= 0.8) {
                startMixInSec = masterDeck.manualOffset;
            } else if (Number(masterTrack.intro_trim || 0) > 0) {
                startMixInSec = Number(masterTrack.intro_trim);
            }
        }

        try {
            const res = await fetch('/api/dj/auto_session/start', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({
                    folder,
                    start_track: startTrack,
                    transition_type: transMode,
                    effect: 'auto',
                    concierto,
                    short_mix: shortMix,
                    handoff_track: handoffPath,
                    handoff_sec: handoffSec,
                    handoff_rate: handoffRate,
                    ...(startMixInSec !== null ? { start_mix_in_sec: startMixInSec } : {}),
                }),
            });
            const data = await res.json();
            if (!res.ok || data.status !== 'ok') {
                throw new Error(data.error || 'Échec démarrage Auto-DJ Pixel');
            }
            if (!autoDJ || autoSession.gen !== myGen) {
                fetch('/api/dj/auto_session/stop', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({ session_id: data.session_id }),
                }).catch(() => {});
                return;
            }

            autoSession.active = true;
            autoSession.starting = false;
            autoSession.sessionId = data.session_id;
            autoSession.folderLabel = data.folder_label || folder || 'Bibliothèque';
            autoSession.nextFetchIdx = 1;
            autoSession.nextStartCtxTime = ctx.currentTime + 0.05;
            autoSession.nextDeckId = 'a';
            autoSession.segments = [];
            autoSession.preloaded = {};
            autoSession.currentSeg = null;
            autoSession.entryCrossfade = null;
            autoSession.done = false;
            if (data.queue) updateAutoQueue(data.queue);
            renderAutoQueueBar();

            label.textContent = shortMix
                ? `AUTO-DJ : MIX COURTS (${data.track_count} titres)`
                : `AUTO-DJ : PIXEL (${data.track_count} titres)`;
            const pre0 = await preloadAutoChunk(0, data.part0_url, data.part0_meta || {}, myGen);
            if (!pre0 || !autoSession.active || autoSession.gen !== myGen) return;

            if (keepHandoffSeg && autoSession.handoffOutSeg === keepHandoffSeg) {
                fadeOutAndStopAutoSeg(keepHandoffSeg, ctx.currentTime + 0.04, 0.25, true);
                autoSession.handoffOutSeg = null;
            }

            const p0Meta = pre0.meta || {};
            const liveStillPlaying = !!(liveDeck && (liveDeck.manualPlay || !liveDeck.audio.paused));
            if (liveStillPlaying && liveDeck.manualPlay && p0Meta.handoff_sec > 0 && handoffCtxTarget > 0) {
                // Keep manual playback completely intact until ~160ms before exact handoff point
                while (autoSession.active && autoSession.gen === myGen && (handoffCtxTarget - ctx.currentTime) > 0.18) {
                    await sleep(40);
                }
                if (!autoSession.active || autoSession.gen !== myGen) return;

                const stillNow = !!(liveDeck.manualPlay && liveDeck.track && liveDeck.track.path === handoffPath);
                if (stillNow) {
                    const swapCtx = Math.max(ctx.currentTime + 0.045, handoffCtxTarget);
                    const posAtSwap = getDeckPositionAtCtx(liveDeck, swapCtx);
                    const hRate = p0Meta.handoff_rate > 0 ? p0Meta.handoff_rate : handoffRate;
                    const approxPart0Offset = Math.max(0, (posAtSwap - p0Meta.handoff_sec) / Math.max(0.5, hRate));
                    const align = alignBuffersForSeamlessHandoff(liveDeck.audioBuffer, posAtSwap, pre0.audioBuf, approxPart0Offset, hRate, 1.0);
                    const part0Offset = align.matchedSec;
                    const handoffFadeSec = (align.corr >= 0.35) ? 0.032 : 0.065;
                    const handoffGain = (align.corr >= 0.35) ? align.gainRatio : 1.0;

                    const cutLimit = (p0Meta.mix_cut_sec > 0 && p0Meta.mix_cut_sec < pre0.audioBuf.duration - 0.5)
                        ? p0Meta.mix_cut_sec
                        : pre0.audioBuf.duration;
                    if (part0Offset < cutLimit - 3.0) {
                        const targetDeckId = liveDeck.id;
                        const otherDeckId = targetDeckId === 'a' ? 'b' : 'a';
                        const prevNorm = (liveDeck.nodes && liveDeck.nodes.inputNormGain) ? Math.max(0.05, liveDeck.nodes.inputNormGain.gain.value || 1.0) : 1.0;
                        const seg0 = commitAutoSegment(0, swapCtx, {
                            exactCtx: true,
                            deckId: targetDeckId,
                            offsetSec: part0Offset,
                            fadeInSec: handoffFadeSec,
                            linearFade: true,
                            targetGain: handoffGain,
                        });
                        stopManualAudioSource(targetDeckId, false, handoffFadeSec, swapCtx);
                        if (isDeckPlaying(decks[otherDeckId])) {
                            stopManualAudioSource(otherDeckId, false, 0.35, swapCtx);
                        }
                        // Hold prevNorm through the 32ms swap, then glide cleanly to OpenAudio -14 LUFS normalization
                        if (liveDeck.nodes && liveDeck.nodes.inputNormGain && seg0 && seg0.fadeGain) {
                            const autoRes = computeDeckInputNormGain({ autoSeg: seg0, id: targetDeckId });
                            const targetNorm = Math.max(0.05, autoRes.gain);
                            const settleAt = swapCtx + handoffFadeSec + 0.03;
                            const effectiveStartNorm = Math.max(0.05, Math.min(4.0, prevNorm * handoffGain));
                            liveDeck.nodes.inputNormGain.gain.cancelScheduledValues(ctx.currentTime);
                            liveDeck.nodes.inputNormGain.gain.setValueAtTime(prevNorm, ctx.currentTime);
                            liveDeck.nodes.inputNormGain.gain.setValueAtTime(prevNorm, settleAt);
                            liveDeck.nodes.inputNormGain.gain.linearRampToValueAtTime(effectiveStartNorm, settleAt + 0.08);
                            liveDeck.nodes.inputNormGain.gain.linearRampToValueAtTime(targetNorm, settleAt + 1.48);

                            seg0.fadeGain.gain.setValueAtTime(handoffGain, settleAt);
                            seg0.fadeGain.gain.linearRampToValueAtTime(1.0, settleAt + 0.08);
                        }
                    } else {
                        const targetDeckId = liveDeck.id === 'a' ? 'b' : 'a';
                        const swapCtxFallback = ctx.currentTime + 0.05;
                        const xfEl = document.getElementById('crossfader');
                        autoSession.entryCrossfade = {
                            fromXf: parseFloat((xfEl && xfEl.value) || (liveDeck.id === 'a' ? '0' : '1')),
                            toXf: targetDeckId === 'a' ? 0.0 : 1.0,
                            startCtx: swapCtxFallback,
                            dur: 1.8,
                        };
                        commitAutoSegment(0, swapCtxFallback, { exactCtx: true, deckId: targetDeckId, fadeInSec: 1.6 });
                        stopManualAudioSource(liveDeck.id, false, 1.8, swapCtxFallback);
                    }
                } else {
                    commitAutoSegment(0, ctx.currentTime + 0.05);
                }
            } else if (liveStillPlaying) {
                // <18s remaining on live manual deck (or non-buffer HTMLAudio playback): smooth 2.0s DJ crossfade into Auto-DJ opposite deck
                const targetDeckId = liveDeck.id === 'a' ? 'b' : 'a';
                const swapCtx = ctx.currentTime + 0.05;
                const xfEl = document.getElementById('crossfader');
                autoSession.entryCrossfade = {
                    fromXf: parseFloat((xfEl && xfEl.value) || (liveDeck.id === 'a' ? '0' : '1')),
                    toXf: targetDeckId === 'a' ? 0.0 : 1.0,
                    startCtx: swapCtx,
                    dur: 2.0,
                };
                commitAutoSegment(0, swapCtx, { exactCtx: true, deckId: targetDeckId, fadeInSec: 1.8 });
                if (liveDeck.manualPlay) {
                    stopManualAudioSource(liveDeck.id, false, 2.0, swapCtx);
                } else {
                    stopManualAudioSource(liveDeck.id, false);
                }
            } else {
                commitAutoSegment(0, ctx.currentTime + 0.05);
            }
            pumpAutoSessionQueue(data.session_id, myGen);
        } catch (err) {
            if (autoSession.gen === myGen) {
                await stopPixelAutoSession(false, false);
                alert(`Impossible de lancer Auto-DJ Pixel : ${err.message || err}`);
            }
        }
    }

    function drawWaveform(deck) {
        const canvas = document.getElementById(`${deck.id}-wave`);
        if (!canvas) return;
        const wideTitleEl = document.getElementById(`${deck.id}-wide-title`);
        if (wideTitleEl) {
            const tr = deck.track;
            const wantTitle = tr
                ? `${tr.title || 'Sans titre'}${tr.artist ? ' — ' + tr.artist : ''}${tr.bpm > 0 ? ` · ${tr.bpm.toFixed(1)} BPM` : ''}${tr.camelot ? ` · ${tr.camelot}` : ''}`
                : 'Aucune piste chargée';
            if (wideTitleEl.textContent !== wantTitle) wideTitleEl.textContent = wantTitle;
        }

        const wCtx = canvas.getContext('2d');
        const W = canvas.width;
        const H = canvas.height;
        wCtx.clearRect(0, 0, W, H);
        wCtx.fillStyle = '#04070e';
        wCtx.fillRect(0, 0, W, H);

        const dur = getDeckDuration(deck);
        const cur = getDeckPosition(deck);
        const vp = getWaveViewport(deck, dur);
        const panEl = document.getElementById(`${deck.id}-wave-pan`);
        if (panEl) {
            const showPan = vp.zoom > 1.01 && dur > 0 && vp.span < dur;
            panEl.classList.toggle('hidden', !showPan);
            if (showPan && document.activeElement !== panEl) {
                const maxPan = Math.max(0.001, dur - vp.span);
                panEl.value = String(Math.max(0, Math.min(1, vp.start / maxPan)).toFixed(4));
            }
        }

        const timeToX = (sec) => (vp.span > 0 ? ((sec - vp.start) / vp.span) * W : 0);

        // Subtle center baseline & adaptive time ruler ticks (every 5s/15s/30s/60s)
        const waveMidY = (H - 12) * 0.52;
        wCtx.fillStyle = 'rgba(148, 163, 184, 0.10)';
        wCtx.fillRect(0, waveMidY, W, 1);

        if (vp.span > 0) {
            const stepSec = vp.span <= 45 ? 5 : (vp.span <= 120 ? 15 : (vp.span <= 240 ? 30 : 60));
            const firstTick = Math.ceil(vp.start / stepSec) * stepSec;
            wCtx.font = '10px "JetBrains Mono", monospace';
            for (let t = firstTick; t <= vp.end; t += stepSec) {
                const tx = timeToX(t);
                if (tx < 12 || tx > W - 26) continue;
                wCtx.fillStyle = 'rgba(148, 163, 184, 0.09)';
                wCtx.fillRect(tx, 0, 1, H - 12);
                wCtx.fillStyle = 'rgba(148, 163, 184, 0.45)';
                wCtx.fillText(fmtTime(t), tx + 3, H - 2);
            }
        }

        const peaks = deck.peaks || [];
        if (peaks.length > 0 && dur > 0 && vp.span > 0) {
            const accent = deck.id === 'a' ? '#22d3ee' : '#c084fc';
            const maxHalfH = (H - 16) * 0.46;
            const bStart = (vp.start / dur) * peaks.length;
            const bSpan = (vp.span / dur) * peaks.length;
            const pxStep = 2;
            for (let x = 0; x < W; x += pxStep) {
                const bf0 = bStart + (x / W) * bSpan;
                const bf1 = bStart + ((x + pxStep) / W) * bSpan;
                const i0 = Math.max(0, Math.min(peaks.length - 1, Math.floor(bf0)));
                const i1 = Math.max(i0 + 1, Math.min(peaks.length, Math.ceil(bf1)));
                let p = 0;
                for (let k = i0; k < i1; k++) {
                    if (peaks[k] > p) p = peaks[k];
                }
                const tCol = vp.start + ((x + pxStep * 0.5) / W) * vp.span;
                const amp = Math.max(1.5, p * maxHalfH);
                wCtx.fillStyle = tCol <= cur ? accent : 'rgba(148, 163, 184, 0.36)';
                wCtx.fillRect(x, waveMidY - amp, Math.max(1, pxStep - 0.4), amp * 2);
            }
        }

        if (deck.track && dur > 0 && vp.span > 0) {
            const effIntro = getEffectiveIntroSec(deck, dur);
            if (effIntro >= vp.start - 2 && effIntro <= vp.end + 2) {
                const isActiveIn = (cueDragState.active && cueDragState.deckId === deck.id && cueDragState.marker === 'in')
                    || (cueDragState.hoveredDeck === deck.id && cueDragState.hoveredMarker === 'in');
                const mx = Math.max(4, Math.min(W - 4, timeToX(effIntro)));
                wCtx.fillStyle = isActiveIn ? '#6ee7b7' : '#10b981';
                wCtx.fillRect(mx - (isActiveIn ? 1.5 : 1), 0, isActiveIn ? 3 : 2, H);

                // Top green Mix-In draggable grip handle
                wCtx.beginPath();
                wCtx.moveTo(mx - 6, 0);
                wCtx.lineTo(mx + 6, 0);
                wCtx.lineTo(mx + 6, 10);
                wCtx.lineTo(mx, 15);
                wCtx.lineTo(mx - 6, 10);
                wCtx.closePath();
                wCtx.fill();

                if (isActiveIn) {
                    const labelIn = fmtTime(effIntro);
                    wCtx.font = 'bold 10px "JetBrains Mono", monospace';
                    const tw = wCtx.measureText(labelIn).width + 8;
                    const tx = Math.max(2, Math.min(W - tw - 2, mx - tw * 0.5));
                    wCtx.fillStyle = 'rgba(6, 78, 59, 0.92)';
                    wCtx.fillRect(tx, 16, tw, 15);
                    wCtx.strokeStyle = '#34d399';
                    wCtx.lineWidth = 1;
                    wCtx.strokeRect(tx, 16, tw, 15);
                    wCtx.fillStyle = '#6ee7b7';
                    wCtx.fillText(labelIn, tx + 4, 27);
                }
            }
            const effOutro = getEffectiveOutroSec(deck, dur);
            if (effOutro > 0 && effOutro >= vp.start - 2 && effOutro <= vp.end + 2) {
                const isActiveHandle = (cueDragState.active && cueDragState.deckId === deck.id && cueDragState.marker === 'out')
                    || (cueDragState.hoveredDeck === deck.id && cueDragState.hoveredMarker === 'out');
                const ox = Math.max(4, Math.min(W - 4, timeToX(effOutro)));
                wCtx.fillStyle = isActiveHandle ? '#fde047' : '#f59e0b';
                wCtx.fillRect(ox - (isActiveHandle ? 1.5 : 1), 0, isActiveHandle ? 3 : 2, H);

                // Top draggable grip handle
                wCtx.beginPath();
                wCtx.moveTo(ox - 6, 0);
                wCtx.lineTo(ox + 6, 0);
                wCtx.lineTo(ox + 6, 10);
                wCtx.lineTo(ox, 15);
                wCtx.lineTo(ox - 6, 10);
                wCtx.closePath();
                wCtx.fill();

                if (isActiveHandle) {
                    const labelTxt = fmtTime(effOutro);
                    wCtx.font = 'bold 10px "JetBrains Mono", monospace';
                    const tw = wCtx.measureText(labelTxt).width + 8;
                    const tx = Math.max(2, Math.min(W - tw - 2, ox - tw * 0.5));
                    wCtx.fillStyle = 'rgba(15, 23, 42, 0.92)';
                    wCtx.fillRect(tx, 16, tw, 15);
                    wCtx.strokeStyle = '#fbbf24';
                    wCtx.lineWidth = 1;
                    wCtx.strokeRect(tx, 16, tw, 15);
                    wCtx.fillStyle = '#fde047';
                    wCtx.fillText(labelTxt, tx + 4, 27);
                }
            }

            // Active Beat/Manual Loop highlight band
            if (deck.loopActive && deck.loopEnd > deck.loopStart && deck.loopEnd >= vp.start && deck.loopStart <= vp.end) {
                const lx0 = Math.max(0, timeToX(deck.loopStart));
                const lx1 = Math.min(W, timeToX(deck.loopEnd));
                if (lx1 > lx0) {
                    wCtx.fillStyle = 'rgba(34, 197, 94, 0.18)';
                    wCtx.fillRect(lx0, 0, lx1 - lx0, H);
                    wCtx.fillStyle = '#4ade80';
                    wCtx.fillRect(lx0, 0, 2, H);
                    wCtx.fillRect(Math.max(0, lx1 - 2), 0, 2, H);
                }
            }

            // Hot Cue 1..8 markers (DDJ-FLX4 / Performance Pads)
            if (Array.isArray(deck.hotcues)) {
                wCtx.font = 'bold 9px "JetBrains Mono", monospace';
                for (let hcIdx = 0; hcIdx < deck.hotcues.length; hcIdx++) {
                    const hcSec = deck.hotcues[hcIdx];
                    if (typeof hcSec !== 'number' || hcSec < vp.start - 1 || hcSec > vp.end + 1) continue;
                    const hx = Math.max(2, Math.min(W - 12, timeToX(hcSec)));
                    wCtx.fillStyle = '#38bdf8';
                    wCtx.fillRect(hx, 0, 1.5, H - 12);
                    wCtx.fillStyle = 'rgba(8, 47, 73, 0.92)';
                    wCtx.fillRect(hx + 1, H - 25, 12, 12);
                    wCtx.strokeStyle = '#38bdf8';
                    wCtx.lineWidth = 1;
                    wCtx.strokeRect(hx + 1, H - 25, 12, 12);
                    wCtx.fillStyle = '#e0f2fe';
                    wCtx.fillText(String(hcIdx + 1), hx + 4, H - 16);
                }
            }
        }

        // Playhead
        if (dur > 0 && vp.span > 0 && cur >= vp.start && cur <= vp.end) {
            const px = timeToX(cur);
            wCtx.fillStyle = '#ffffff';
            wCtx.fillRect(px - 1, 0, 2, H);
        }
    }

    function updateDualPhaseBadge(badge) {
        if (!badge) return false;
        if (autoSession.active) {
            badge.textContent = 'AUTO-DJ PIXEL ACTIF';
            badge.className = 'phase-badge locked';
            return false;
        }
        if (decks.a.scrollData && decks.b.scrollData) {
            const curA = getDeckPosition(decks.a);
            const rateA = getDeckRate(decks.a);
            const pA = (60.0 / Math.max(60, getEffectiveBaseBPM(decks.a, curA) || 120)) / rateA;
            const curB = getDeckPosition(decks.b);
            const rateB = getDeckRate(decks.b);
            const beatA = findBeatFromGrid(decks.a, curA, false, 0);
            const beatB = findBeatFromGrid(decks.b, curB, false, 0);
            let diff = ((beatB - curB) / rateB) - ((beatA - curA) / rateA);
            while (diff > pA * 0.5) diff -= pA;
            while (diff < -pA * 0.5) diff += pA;
            const diffMs = Math.round(diff * 1000);
            if (Math.abs(diffMs) <= 18) {
                badge.textContent = `● BIPS ALIGNÉS (${diffMs >= 0 ? '+' : ''}${diffMs}ms)`;
                badge.className = 'phase-badge locked';
                return true;
            }
            badge.textContent = `Δ BIPS : ${diffMs >= 0 ? '+' : ''}${diffMs}ms`;
            badge.className = 'phase-badge offset';
            return false;
        }
        badge.textContent = (decks.a.track || decks.b.track)
            ? 'Charge les 2 pistes pour comparer les bips'
            : 'En attente des 2 pistes';
        badge.className = 'phase-badge';
        return false;
    }

    function drawDualScrollingWaveform() {
        const panel = document.getElementById('dual-scroll-panel');
        const canvas = document.getElementById('dual-scroll-wave');
        const badge = document.getElementById('beat-phase-badge');
        if (!panel || !canvas || panel.classList.contains('hidden')) return;

        if (panel.classList.contains('collapsed')) {
            updateDualPhaseBadge(badge);
            return;
        }

        const wCtx = canvas.getContext('2d');
        const W = canvas.width;
        const H = canvas.height;
        const centerX = W * 0.5;
        const zoomEl = document.getElementById('dual-zoom-select');
        const viewEl = document.getElementById('dual-view-mode');
        const windowSec = Math.max(4, parseFloat((zoomEl && zoomEl.value) || '10'));
        const halfWin = windowSec * 0.5;
        const viewMode = (viewEl && viewEl.value) || 'overlay';

        wCtx.clearRect(0, 0, W, H);
        wCtx.fillStyle = '#03060c';
        wCtx.fillRect(0, 0, W, H);

        // Subtle speaker-time ruler grid every 1s
        wCtx.strokeStyle = 'rgba(148, 163, 184, 0.08)';
        wCtx.lineWidth = 1;
        for (let s = -Math.floor(halfWin); s <= Math.floor(halfWin); s++) {
            const gx = centerX + (s / windowSec) * W;
            wCtx.beginPath();
            wCtx.moveTo(gx, 0);
            wCtx.lineTo(gx, H);
            wCtx.stroke();
        }

        if (viewMode === 'split') {
            wCtx.fillStyle = 'rgba(148, 163, 184, 0.14)';
            wCtx.fillRect(0, Math.floor(H * 0.5), W, 1);
        } else {
            wCtx.fillStyle = 'rgba(148, 163, 184, 0.12)';
            wCtx.fillRect(0, Math.floor(H * 0.5), W, 1);
        }

        const drawLane = (deck, baseY, maxAmp, waveRgba, kickRgba, beatColor, pipTop) => {
            if (!deck || !deck.scrollData) return null;
            const sd = deck.scrollData;
            const cur = getDeckPosition(deck);
            const rate = getDeckRate(deck);
            const dur = getDeckDuration(deck);

            // Draw high-res scrolling waveform envelope + bass kick transients
            for (let x = 0; x < W; x += 2) {
                const dtSpeaker = ((x - centerX) / W) * windowSec;
                const trackT = cur + dtSpeaker * rate;
                if (trackT < 0 || trackT >= dur) continue;
                const bIdx = Math.floor(trackT / sd.stepSec);
                if (bIdx < 0 || bIdx >= sd.env.length) continue;

                const amp = Math.max(1.5, sd.env[bIdx] * maxAmp);
                const isKick = sd.bass[bIdx] > 0.38;
                wCtx.fillStyle = isKick ? kickRgba : waveRgba;
                if (viewMode === 'overlay') {
                    // Up/down symmetric with kick highlights
                    if (deck.id === 'a') {
                        wCtx.fillRect(x, baseY - amp, 1.8, amp);
                        wCtx.fillStyle = 'rgba(34, 211, 238, 0.20)';
                        wCtx.fillRect(x, baseY, 1.8, amp * 0.55);
                    } else {
                        wCtx.fillRect(x, baseY, 1.8, amp);
                        wCtx.fillStyle = 'rgba(192, 132, 252, 0.20)';
                        wCtx.fillRect(x, baseY - amp * 0.55, 1.8, amp * 0.55);
                    }
                } else {
                    wCtx.fillRect(x, baseY - amp, 1.8, amp * 2);
                }
            }

            // Draw steady DP-tracked beat-grid markers ("bips du rythme") aligned to real speaker timing
            const period = 60.0 / Math.max(60, getEffectiveBaseBPM(deck, cur) || 120);
            const beats = sd.beats;
            wCtx.strokeStyle = beatColor;
            wCtx.fillStyle = beatColor;
            wCtx.lineWidth = 1.5;

            if (beats && beats.length >= 2) {
                const minT = cur - halfWin * rate - 0.5;
                const maxT = cur + halfWin * rate + 0.5;
                const i0 = Math.max(0, lowerBoundBeatIdx(beats, minT));
                for (let k = i0; k < beats.length; k++) {
                    const bt = beats[k];
                    if (bt > maxT) break;
                    const dtSpeaker = (bt - cur) / rate;
                    const bx = centerX + (dtSpeaker / windowSec) * W;
                    if (bx < -4 || bx > W + 4) continue;

                    wCtx.beginPath();
                    if (viewMode === 'overlay') {
                        wCtx.moveTo(bx, pipTop ? 4 : baseY - 22);
                        wCtx.lineTo(bx, pipTop ? baseY + 22 : H - 4);
                    } else {
                        wCtx.moveTo(bx, pipTop ? 3 : Math.floor(H * 0.5) + 2);
                        wCtx.lineTo(bx, pipTop ? Math.floor(H * 0.5) - 2 : H - 3);
                    }
                    wCtx.stroke();

                    const pipY = pipTop ? 6 : H - 6;
                    wCtx.beginPath();
                    wCtx.moveTo(bx, pipY - 4);
                    wCtx.lineTo(bx + 4, pipY);
                    wCtx.lineTo(bx, pipY + 4);
                    wCtx.lineTo(bx - 4, pipY);
                    wCtx.closePath();
                    wCtx.fill();
                }
            }
            return { cur, rate, period };
        };

        if (viewMode === 'overlay') {
            drawLane(decks.a, H * 0.5, H * 0.42, 'rgba(34, 211, 238, 0.52)', '#67e8f9', 'rgba(34, 211, 238, 0.85)', true);
            drawLane(decks.b, H * 0.5, H * 0.42, 'rgba(192, 132, 252, 0.52)', '#e9d5ff', 'rgba(216, 180, 254, 0.85)', false);
        } else {
            drawLane(decks.a, H * 0.25, H * 0.20, 'rgba(34, 211, 238, 0.60)', '#67e8f9', 'rgba(34, 211, 238, 0.90)', true);
            drawLane(decks.b, H * 0.75, H * 0.20, 'rgba(192, 132, 252, 0.60)', '#e9d5ff', 'rgba(216, 180, 254, 0.90)', false);
        }

        // Update Phase Delta Badge + center lock glow
        const phaseAligned = updateDualPhaseBadge(badge);

        // Fixed Center Playhead Line ("NOW")
        if (phaseAligned) {
            wCtx.fillStyle = 'rgba(16, 185, 129, 0.16)';
            wCtx.fillRect(centerX - 10, 0, 20, H);
        }
        wCtx.fillStyle = phaseAligned ? '#10b981' : '#ffffff';
        wCtx.fillRect(centerX - 1, 0, 2.5, H);
    }

    function renderLoop() {
        // Sync active Pixel OpenAudio segment on the hardware audio clock
        if (autoSession.active && ctx) {
            const now = ctx.currentTime;
            while (autoSession.segments.length > 1 && autoSession.segments[0].endCtxTime < now - 2.0) {
                const oldSeg = autoSession.segments.shift();
                if (decks[oldSeg.deckId].autoSeg === oldSeg) {
                    decks[oldSeg.deckId].autoSeg = null;
                }
            }
            const activeSeg = autoSession.segments.find(s => now >= (s.launchCtxTime ?? s.startCtxTime) && now < s.endCtxTime);
            if (activeSeg) {
                if (autoSession.currentSeg !== activeSeg) {
                    autoSession.currentSeg = activeSeg;
                    applyAutoSegmentToDeck(activeSeg);
                }
                // Lazy-commit next chunk only within 18s of transition so user overrides stay editable up to then
                const remSec = activeSeg.endCtxTime - now;
                const nextIdx = activeSeg.idx + 1;
                if (!autoSession.mixNowInFlight && remSec <= 18.0 && !autoSession.segments.some(s => s.idx === nextIdx) && autoSession.preloaded[nextIdx]) {
                    commitAutoSegment(nextIdx, activeSeg.endCtxTime);
                }

                const elapsed = Math.max(0, now - activeSeg.startCtxTime);
                const tSec = (activeSeg.meta && activeSeg.meta.transition_sec) || 0;
                const xfEl = document.getElementById('crossfader');
                const endXf = activeSeg.deckId === 'a' ? 0.0 : 1.0;
                const startXf = 1.0 - endXf;
                if (autoSession.entryCrossfade && activeSeg.idx === 0) {
                    const ec = autoSession.entryCrossfade;
                    const u = Math.max(0, Math.min(1, (now - ec.startCtx) / Math.max(0.1, ec.dur)));
                    const eased = 0.5 * (1.0 - Math.cos(Math.PI * u));
                    const v = ec.fromXf + (ec.toXf - ec.fromXf) * eased;
                    xfEl.value = v.toFixed(3);
                    updateCrossfaderGain(v);
                    if (u >= 1.0) autoSession.entryCrossfade = null;
                } else if (activeSeg.idx > 0 && tSec > 0.2 && elapsed < tSec) {
                    const u = Math.max(0, Math.min(1, elapsed / tSec));
                    const eased = 0.5 * (1.0 - Math.cos(Math.PI * u));
                    xfEl.value = (startXf + (endXf - startXf) * eased).toFixed(3);
                } else {
                    xfEl.value = String(endXf);
                }
            } else if (!autoSession.done && !autoSession.mixNowInFlight && autoSession.segments.length > 0) {
                // Recovery guard: if the previous chunk finished before the next chunk finished preloading,
                // commit the next chunk immediately once available instead of stalling in silence!
                const lastSeg = autoSession.segments[autoSession.segments.length - 1];
                const nextIdx = lastSeg.idx + 1;
                if (now >= lastSeg.endCtxTime && autoSession.preloaded[nextIdx]) {
                    commitAutoSegment(nextIdx, now + 0.05);
                }
            } else if (autoSession.done && autoSession.segments.every(s => s.endCtxTime <= now)) {
                stopPixelAutoSession(false);
            }
        }

        for (const id of ['a', 'b']) {
            const d = decks[id];
            if (!d.autoSeg && !d.manualPlay && d.loopActive && !d.audio.paused && d.audio.currentTime >= d.loopEnd) {
                d.audio.currentTime = d.loopStart;
            }
            if (d.track) {
                const dur = getDeckDuration(d);
                let cur = getDeckPosition(d);
                if (autoSession.active && !d.autoSeg && !d.manualPlay && d.audio.paused) {
                    cur = 0;
                }
                document.getElementById(`${id}-elapsed`).textContent = fmtTime(cur);
                document.getElementById(`${id}-remaining`).textContent = `-${fmtTime(Math.max(0, dur - cur))}`;

                const alertEl = document.getElementById(`${id}-mix-alert`);
                if (cueDragState.active && cueDragState.deckId === id) {
                    if (cueDragState.marker === 'in') {
                        alertEl.textContent = `🟢 MIX-IN : ${fmtTime(getEffectiveIntroSec(d, dur))}`;
                    } else {
                        alertEl.textContent = `🎯 MIX-OUT : ${fmtTime(getEffectiveOutroSec(d, dur))}`;
                    }
                    alertEl.className = 'mix-alert ready';
                } else if (d.downloading) {
                    alertEl.textContent = '⬇ TÉLÉCHARGEMENT EN COURS...';
                    alertEl.className = 'mix-alert ready';
                } else if (d.autoSeg) {
                    const m = d.autoSeg.meta || {};
                    const tSec = m.transition_sec || 0;
                    const remSeg = d.autoSeg.endCtxTime - ctx.currentTime;
                    if (autoSession.mixNowInFlight || (autoSession.mixNowCountdownTo > ctx.currentTime)) {
                        const waitS = Math.max(1, Math.ceil(autoSession.mixNowCountdownTo - ctx.currentTime));
                        alertEl.textContent = autoSession.mixNowPinned
                            ? `🎯 MIX-OUT AJUSTÉ DANS ${waitS}s`
                            : `⚡ MIX IMMÉDIAT PIXEL DANS ${waitS}s`;
                        alertEl.className = 'mix-alert ready';
                    } else if (d.autoSeg.idx > 0 && tSec > 0 && cur < tSec) {
                        alertEl.textContent = `⚡ ${m.transition_note || 'MIX'} (${Math.ceil(tSec - cur)}s)`;
                        alertEl.className = 'mix-alert ready';
                    } else if (remSeg <= 20 && dur > 20) {
                        alertEl.textContent = `● MIX PIXEL DANS ${Math.ceil(Math.max(0, remSeg))}s`;
                        alertEl.className = 'mix-alert ready';
                    } else {
                        alertEl.textContent = m.short_mix ? `⚡ PIXEL COURT (${m.pace || 'short'})` : `● PIXEL AUTO (${m.pace || 'auto'})`;
                        alertEl.className = 'mix-alert ready';
                    }
                } else if (autoSession.active && d.manualPlay) {
                    alertEl.textContent = '⏳ RELAIS PIXEL EN COURS...';
                    alertEl.className = 'mix-alert ready';
                } else if (autoSession.active) {
                    const mDeck = autoSession.currentSeg ? decks[autoSession.currentSeg.deckId] : null;
                    const remActive = (mDeck && mDeck.autoSeg && ctx) ? Math.max(0, mDeck.autoSeg.endCtxTime - ctx.currentTime) : 0;
                    const tagPrefix = d.track.forced ? '🔒 IMPOSÉE · SUIVANTE' : '⏭ SUIVANTE AUTO';
                    if (remActive > 0) {
                        alertEl.textContent = `${tagPrefix} (dans ${fmtTime(remActive)})`;
                    } else {
                        alertEl.textContent = tagPrefix;
                    }
                    alertEl.className = 'mix-alert ready';
                } else if (d.syncLockMsg && performance.now() < d.syncLockUntil) {
                    alertEl.textContent = d.syncLockMsg;
                    alertEl.className = 'mix-alert ready';
                } else if (d.track.outro_start > 0 && dur > 0) {
                    const delta = d.track.outro_start - cur;
                    if (delta <= 0 && cur < dur - 5) {
                        alertEl.textContent = '● FENÊTRE DE MIX ACTIVE';
                        alertEl.className = 'mix-alert ready';
                    } else if (delta > 0 && delta <= 20) {
                        alertEl.textContent = `Mix dans ${Math.ceil(delta)}s`;
                        alertEl.className = 'mix-alert';
                    } else {
                        alertEl.textContent = '';
                    }
                } else {
                    alertEl.textContent = '';
                }
            }
            drawWaveform(d);
        }
        drawDualScrollingWaveform();

        // Update Library Pre-listen scrubber & time
        if (cueState.libTrack && cueState.libAudio && !cueState.libSeeking) {
            const cur = cueState.libAudio.currentTime || 0;
            const dur = cueState.libAudio.duration || cueState.libTrack.duration || 0;
            const tEl = document.getElementById('lib-prelisten-time');
            const sEl = document.getElementById('lib-prelisten-seek');
            if (tEl) tEl.textContent = `${fmtTime(cur)} / ${fmtTime(dur)}`;
            if (sEl && dur > 0) {
                sEl.max = String(dur.toFixed(1));
                sEl.value = String(cur.toFixed(1));
            }
        }

        // Master VU Meter
        if (masterAnalyser) {
            const bins = new Uint8Array(masterAnalyser.frequencyBinCount);
            masterAnalyser.getByteFrequencyData(bins);
            const avg = bins.reduce((a, b) => a + b, 0) / bins.length;
            document.getElementById('vu-master').style.width = `${Math.min(100, Math.round((avg / 180) * 100))}%`;
        }
        if (typeof updateFLX4VuMeters === 'function') updateFLX4VuMeters();
        requestAnimationFrame(renderLoop);
    }

    // Recording Logic (MediaRecorder capturing Master Audio Bus)
    function toggleRecording() {
        ensureAudioContext();
        const btn = document.getElementById('rec-btn');
        if (!mediaRecorder || mediaRecorder.state === 'inactive') {
            recChunks = [];
            recTracklist = [];
            const mime = MediaRecorder.isTypeSupported('audio/webm;codecs=opus') ? 'audio/webm;codecs=opus' : 'audio/webm';
            mediaRecorder = new MediaRecorder(recDest.stream, { mimeType: mime, audioBitsPerSecond: 256000 });
            mediaRecorder.ondataavailable = (e) => {
                if (e.data && e.data.size > 0) recChunks.push(e.data);
            };
            mediaRecorder.onstop = uploadFinishedRecording;
            mediaRecorder.start(1000);

            recStartMs = Date.now();
            btn.classList.add('recording');
            document.getElementById('rec-label').textContent = 'STOP REC';
            if (decks[activeMasterDeck].track) appendRecTracklist(decks[activeMasterDeck].track);
            recTimerHandle = setInterval(() => {
                document.getElementById('rec-timer').textContent = fmtTime((Date.now() - recStartMs) / 1000.0);
            }, 500);
        } else {
            mediaRecorder.stop();
            clearInterval(recTimerHandle);
            btn.classList.remove('recording');
            document.getElementById('rec-label').textContent = 'REC';
        }
    }

    async function uploadFinishedRecording() {
        const durSec = Math.max(1, (Date.now() - recStartMs) / 1000.0);
        recStartMs = 0;
        document.getElementById('rec-timer').textContent = '00:00';
        const blob = new Blob(recChunks, { type: 'audio/webm' });
        const title = prompt('Nom du mix enregistré :', `Pixel DJ Mix ${new Date().toLocaleDateString('fr-FR')}`) || 'Pixel DJ Mix';
        const fd = new FormData();
        fd.append('audio', blob, 'live_mix.webm');
        fd.append('title', title);
        fd.append('duration_sec', durSec.toFixed(1));
        fd.append('tracklist', JSON.stringify(recTracklist));

        const res = await fetch('/api/dj/recordings/save', { method: 'POST', body: fd });
        const data = await res.json();
        if (res.ok) {
            await loadRecordingsModal();
            openYouTubeModal(data.recording ? data.recording.id : '');
        } else {
            alert(`Erreur sauvegarde : ${data.error || 'inconnue'}`);
        }
    }

    // Library Loading & Rendering (local ~/Musique + USB + custom directories)
    async function loadFolders() {
        const res = await fetch('/api/dj/folders');
        if (!res.ok) return;
        const data = await res.json();
        const sel = document.getElementById('folder-select');
        const prev = sel.value || localStorage.getItem('pixel_dj_folder') || '__all__';
        sel.innerHTML = '<option value="__all__">🎵 ~/Musique (Tous les dossiers)</option>';

        const sources = Array.isArray(data.sources) ? data.sources : [];
        if (sources.length) {
            const groups = {
                usb: { label: '🔌 Périphériques USB', items: sources.filter(s => s.kind === 'usb') },
                custom: { label: '📂 Dossiers personnalisés', items: sources.filter(s => s.kind === 'custom') },
                music: { label: '📁 ~/Musique', items: sources.filter(s => s.kind === 'music') },
            };
            for (const key of ['usb', 'custom', 'music']) {
                const g = groups[key];
                if (!g.items.length) continue;
                const og = document.createElement('optgroup');
                og.label = g.label;
                for (const s of g.items) {
                    const opt = document.createElement('option');
                    opt.value = s.value;
                    opt.textContent = s.label;
                    og.appendChild(opt);
                }
                sel.appendChild(og);
            }
        } else {
            for (const f of data.folders || []) {
                const opt = document.createElement('option');
                opt.value = f;
                opt.textContent = f;
                sel.appendChild(opt);
            }
        }

        if (prev && Array.from(sel.options).some(o => o.value === prev)) {
            sel.value = prev;
        }
    }

    const dirBrowserState = { current: '', parent: '' };

    async function browseDirectory(dirPath = '') {
        const listEl = document.getElementById('dir-list');
        const scEl = document.getElementById('dir-shortcuts');
        const pathEl = document.getElementById('dir-path-input');
        const infoEl = document.getElementById('dir-audio-info');
        const upBtn = document.getElementById('dir-up-btn');
        if (listEl) listEl.innerHTML = '<div class="empty-msg" style="padding:18px;">Lecture du répertoire...</div>';

        try {
            const res = await fetch(`/api/dj/browse?dir=${encodeURIComponent(dirPath || '')}`);
            const data = await res.json();
            if (!res.ok) throw new Error(data.error || 'Accès impossible');

            dirBrowserState.current = data.current || '';
            dirBrowserState.parent = data.parent || '';
            if (pathEl) pathEl.value = dirBrowserState.current;
            if (upBtn) upBtn.disabled = !dirBrowserState.parent;
            if (infoEl) infoEl.textContent = `${data.audio_count || 0} fichier(s) audio direct(s) ici (+ sous-dossiers)`;

            if (scEl) {
                scEl.innerHTML = '';
                for (const s of data.shortcuts || []) {
                    const btn = document.createElement('button');
                    btn.className = `dir-shortcut-btn${s.kind === 'usb' ? ' usb' : ''}`;
                    btn.textContent = s.label;
                    btn.onclick = () => browseDirectory(s.path);
                    scEl.appendChild(btn);
                }
            }

            if (listEl) {
                const dirs = data.dirs || [];
                if (!dirs.length) {
                    listEl.innerHTML = '<div class="empty-msg" style="padding:18px;">Aucun sous-dossier ici. Clique sur « ✓ Ouvrir ce dossier » si des pistes audio s\'y trouvent.</div>';
                } else {
                    listEl.innerHTML = '';
                    for (const d of dirs) {
                        const row = document.createElement('div');
                        row.className = 'dir-item';
                        row.innerHTML = `<span>📁 ${escapeHtml(d.name)}</span><span class="dir-item-badge mono">${d.audio_count > 0 ? `${d.audio_count} audio` : '→'}</span>`;
                        row.onclick = () => browseDirectory(d.path);
                        listEl.appendChild(row);
                    }
                }
            }
        } catch (err) {
            if (listEl) listEl.innerHTML = `<div class="empty-msg" style="padding:18px;color:#fca5a5;">${escapeHtml(err.message || err)}</div>`;
        }
    }

    function openDirBrowser() {
        const modal = document.getElementById('dir-browser-modal');
        if (!modal) return;
        modal.classList.remove('hidden');
        const curSel = document.getElementById('folder-select') ? document.getElementById('folder-select').value : '';
        const initialDir = curSel && curSel.startsWith('/') ? curSel : '';
        browseDirectory(initialDir);
    }

    async function loadLibrary() {
        const folder = document.getElementById('folder-select').value;
        const q = document.getElementById('search-input').value;
        const res = await fetch(`/api/dj/library?folder=${encodeURIComponent(folder)}&q=${encodeURIComponent(q)}`);
        if (!res.ok) return;
        const data = await res.json();
        libraryTracks = data.tracks || [];
        if (selectedLibraryIndex >= libraryTracks.length) selectedLibraryIndex = Math.max(0, libraryTracks.length - 1);
        document.getElementById('lib-count').textContent = `${libraryTracks.length} pistes`;
        renderLibraryRows();
    }

    function toggleLibraryExpanded(forceState = null) {
        const shell = document.querySelector('.studio-shell');
        const btn = document.getElementById('expand-lib-btn');
        if (!shell) return;
        libraryExpanded = forceState !== null ? !!forceState : !libraryExpanded;
        shell.classList.toggle('library-expanded', libraryExpanded);
        if (btn) {
            btn.classList.toggle('active', libraryExpanded);
            btn.innerHTML = libraryExpanded
                ? '⤡ Réduire <small class="kbd-hint">Espace</small>'
                : '⤢ Plein écran <small class="kbd-hint">Espace</small>';
        }
        if (!libraryExpanded) {
            syncModeButtons();
            drawDualScrollingWaveform();
        }
    }

    function selectLibraryRow(delta) {
        const visible = libraryTracks.slice(0, 400);
        if (!visible.length) return;
        selectedLibraryIndex = Math.max(0, Math.min(visible.length - 1, selectedLibraryIndex + delta));
        renderLibraryRows();
        const sel = document.querySelector('#lib-tbody tr.selected-row');
        if (sel) sel.scrollIntoView({ block: 'nearest' });
    }

    function renderLibraryRows() {
        const tbody = document.getElementById('lib-tbody');
        const mTrack = decks[activeMasterDeck].track;
        if (!libraryTracks.length) {
            tbody.innerHTML = '<tr><td colspan="9" class="empty-msg">Aucune piste trouvée.</td></tr>';
            return;
        }
        tbody.innerHTML = '';
        const lockA = !autoSession.active && isDeckPlaying(decks.a);
        const lockB = !autoSession.active && isDeckPlaying(decks.b);
        const visible = libraryTracks.slice(0, 400);
        for (let idx = 0; idx < visible.length; idx++) {
            const tr = visible[idx];
            const trEl = document.createElement('tr');
            if (idx === selectedLibraryIndex) trEl.classList.add('selected-row');
            let matchBadge = '<span style="color:#64748b">—</span>';
            if (mTrack && mTrack.bpm > 0 && tr.bpm > 0 && tr.path !== mTrack.path) {
                const cd = camelotDistance(mTrack.camelot, tr.camelot);
                const bd = Math.abs(mTrack.bpm - tr.bpm);
                if (cd <= 1 && bd <= 5) matchBadge = '<span class="match-good">★ Parfait</span>';
                else if (cd <= 2 && bd <= 9) matchBadge = '<span class="match-ok">✓ Compatible</span>';
            }
            const winText = tr.analyzed ? `${fmtTime(tr.intro_trim)} / ${fmtTime(tr.outro_start)}` : 'Non analysé';
            const isCueing = !!(cueState.libTrack && cueState.libTrack.path === tr.path);
            trEl.innerHTML = `
                <td>
                    <button class="prelisten-btn${isCueing ? ' active' : ''}" title="${isCueing ? 'Arrêter la pré-écoute' : 'Pré-écouter cette piste dans le casque'}">${isCueing ? '⏹' : '🎧'}</button>
                    <button class="load-btn-a${lockA ? ' locked' : ''}" title="${lockA ? 'Deck A en écoute — mets en pause d\'abord' : 'Charger sur Deck A'}">${lockA ? '🔒 A' : 'A'}</button>
                    <button class="load-btn-b${lockB ? ' locked' : ''}" title="${lockB ? 'Deck B en écoute — mets en pause d\'abord' : 'Charger sur Deck B'}">${lockB ? '🔒 B' : 'B'}</button>
                </td>
                <td><strong>${escapeHtml(tr.title)}</strong></td>
                <td>${escapeHtml(tr.artist || '—')}</td>
                <td>${escapeHtml(tr.folder || '—')}</td>
                <td class="mono">${tr.bpm > 0 ? tr.bpm.toFixed(1) : '—'}</td>
                <td class="mono">${escapeHtml(tr.camelot || '—')}</td>
                <td class="mono">${tr.duration > 0 ? fmtTime(tr.duration) : '—'}</td>
                <td class="mono">${winText}</td>
                <td>${matchBadge}</td>
            `;
            trEl.onclick = (e) => {
                if (e.target.closest('button')) return;
                selectedLibraryIndex = idx;
                renderLibraryRows();
            };
            trEl.querySelector('.prelisten-btn').onclick = () => {
                selectedLibraryIndex = idx;
                toggleLibraryPrelisten(tr);
            };
            trEl.querySelector('.load-btn-a').onclick = () => {
                selectedLibraryIndex = idx;
                if (autoSession.active) imposeAutoNextTrack(tr);
                else loadTrackToDeck('a', tr);
            };
            trEl.querySelector('.load-btn-b').onclick = () => {
                selectedLibraryIndex = idx;
                if (autoSession.active) imposeAutoNextTrack(tr);
                else loadTrackToDeck('b', tr);
            };
            tbody.appendChild(trEl);
        }
    }

    function escapeHtml(str) {
        return String(str || '').replace(/[&<>"']/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
    }

    // YouTube & Recordings Modal
    async function loadRecordingsModal(selectedId = '') {
        const [recRes, ytRes] = await Promise.all([
            fetch('/api/dj/recordings'),
            fetch('/api/dj/youtube/status'),
        ]);
        const recData = await recRes.json();
        const ytData = await ytRes.json();

        const ytBox = document.getElementById('yt-status-box');
        if (ytData.connected) {
            ytBox.innerHTML = `<span style="color:#10b981;font-weight:700;">● Chaîne YouTube connectée</span>`;
        } else if (ytData.has_client_creds) {
            ytBox.innerHTML = `<span style="color:#f59e0b;font-weight:700;">● Identifiants enregistrés — clique sur « Connecter ma chaîne »</span>`;
        } else {
            ytBox.innerHTML = `<span style="color:#94a3b8;">○ Configure Client ID &amp; Secret Google OAuth2 ci-dessous</span>`;
        }
        if (ytData.client_id) document.getElementById('yt-client-id').value = ytData.client_id;

        const listEl = document.getElementById('rec-list');
        const selEl = document.getElementById('pub-rec-select');
        const recs = recData.recordings || [];
        listEl.innerHTML = recs.length ? '' : '<div style="color:#94a3b8;font-size:0.8rem;">Aucun mix enregistré pour le moment. Clique sur REC !</div>';
        selEl.innerHTML = '';

        for (const r of recs) {
            const card = document.createElement('div');
            card.className = 'rec-item';
            card.innerHTML = `
                <div><strong>${escapeHtml(r.title)}</strong> <span class="mono" style="color:#94a3b8">(${fmtTime(r.duration_sec)})</span></div>
                <audio controls src="/api/dj/recordings/audio?id=${encodeURIComponent(r.id)}" style="width:100%;height:30px;"></audio>
                ${r.youtube_url ? `<a href="${escapeHtml(r.youtube_url)}" target="_blank" style="color:#22d3ee;">📺 Voir sur YouTube</a>` : ''}
            `;
            listEl.appendChild(card);

            const opt = document.createElement('option');
            opt.value = r.id;
            opt.textContent = `${r.title} (${fmtTime(r.duration_sec)})`;
            if (selectedId && r.id === selectedId) opt.selected = true;
            selEl.appendChild(opt);
        }
    }

    function openYouTubeModal(selectedId = '') {
        document.getElementById('yt-modal').classList.remove('hidden');
        loadRecordingsModal(selectedId);
    }

    // Wire UI Events
    for (const id of ['a', 'b']) {
        document.getElementById(`${id}-play`).onclick = () => togglePlay(id);
        const cueInitBtn = document.getElementById(`${id}-cue-init`);
        if (cueInitBtn) {
            cueInitBtn.onclick = () => {
                const d = decks[id];
                if (!d.track || autoSession.active) return;
                d.loopActive = false;
                const loopBtn = document.getElementById(`${id}-loop`);
                if (loopBtn) loopBtn.classList.remove('active');
                seekManualDeck(id, 0);
                drawWaveform(d);
                drawDualScrollingWaveform();
            };
        }
        document.getElementById(`${id}-cue`).onclick = () => {
            const d = decks[id];
            if (!d.track || autoSession.active) return;
            const baseCue = d.track.intro_trim > 0 ? d.track.intro_trim : 0;
            const cueSec = d.audioBuffer ? findNearestBeatTime(d.audioBuffer, baseCue, d.track.bpm || 0, false, Math.max(0, baseCue - 0.1)) : baseCue;
            seekManualDeck(id, cueSec);
        };
        document.getElementById(`${id}-sync`).onclick = () => syncDeckBPM(id);
        const pflBtn = document.getElementById(`${id}-pfl`);
        if (pflBtn) pflBtn.onclick = () => toggleDeckPFL(id);
        document.getElementById(`${id}-loop`).onclick = () => {
            const d = decks[id];
            if (!d.track || autoSession.active) return;
            d.loopActive = !d.loopActive;
            if (d.loopActive) {
                const bpm = (d.track.bpm || 120) * getDeckRate(d);
                const curPos = getDeckPosition(d);
                d.loopStart = d.audioBuffer ? findNearestBeatTime(d.audioBuffer, curPos, d.track.bpm || 0, false, 0) : curPos;
                d.loopEnd = d.loopStart + 4.0 * (60.0 / bpm);
                d.beatLoopSize = 4;
                if (d.manualPlay && d.manualPlay.source && d.audioBuffer && d.loopEnd <= d.audioBuffer.duration) {
                    d.manualPlay.source.loopStart = d.loopStart;
                    d.manualPlay.source.loopEnd = d.loopEnd;
                    d.manualPlay.source.loop = true;
                }
            } else {
                d.beatLoopSize = null;
                if (d.manualPlay && d.manualPlay.source && ctx) {
                    d.manualPlay.anchorOffsetSec = getDeckPosition(d);
                    d.manualPlay.anchorCtxTime = ctx.currentTime;
                    d.manualPlay.source.loop = false;
                }
            }
            document.getElementById(`${id}-loop`).classList.toggle('active', d.loopActive);
            if (typeof syncFLX4Leds === 'function') syncFLX4Leds();
        };
        document.getElementById(`${id}-analyze`).onclick = async () => {
            const d = decks[id];
            if (!d.track) return;
            const btn = document.getElementById(`${id}-analyze`);
            btn.textContent = '...';
            try {
                const res = await fetch('/api/dj/analyze', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({ path: d.track.path }),
                });
                const data = await res.json();
                if (res.ok && data.track) {
                    d.track = { ...d.track, ...data.track };
                    updateDeckBPMDisplay(d);
                    document.getElementById(`${id}-key`).textContent = d.track.camelot || '--';
                    drawWaveform(d);
                    loadLibrary();
                }
            } finally {
                btn.textContent = 'HPSS';
            }
        };

        document.getElementById(`${id}-pitch`).oninput = (e) => {
            setDeckPlaybackRate(id, parseFloat(e.target.value));
        };
        document.getElementById(`${id}-pitch`).ondblclick = () => {
            setDeckPlaybackRate(id, 1.0);
        };
        const downBtn = document.getElementById(`${id}-bpm-down`);
        const downFineBtn = document.getElementById(`${id}-bpm-down-fine`);
        const upFineBtn = document.getElementById(`${id}-bpm-up-fine`);
        const upBtn = document.getElementById(`${id}-bpm-up`);
        if (downBtn) downBtn.onclick = () => { ensureAudioContext(); adjustDeckTempoUnit(id, -1.0); };
        if (downFineBtn) downFineBtn.onclick = () => { ensureAudioContext(); adjustDeckTempoUnit(id, -0.1); };
        if (upFineBtn) upFineBtn.onclick = () => { ensureAudioContext(); adjustDeckTempoUnit(id, 0.1); };
        if (upBtn) upBtn.onclick = () => { ensureAudioContext(); adjustDeckTempoUnit(id, 1.0); };

        for (const band of ['Low', 'Mid', 'High']) {
            const eqEl = document.getElementById(`${id}-eq-${band.toLowerCase()}`);
            eqEl.oninput = (e) => {
                ensureAudioContext();
                if (decks[id].nodes && ctx) {
                    decks[id].nodes[`eq${band}`].gain.setTargetAtTime(parseFloat(e.target.value), ctx.currentTime, 0.02);
                }
            };
            eqEl.ondblclick = () => {
                eqEl.value = '0';
                ensureAudioContext();
                if (decks[id].nodes && ctx) {
                    decks[id].nodes[`eq${band}`].gain.setTargetAtTime(0, ctx.currentTime, 0.02);
                }
            };
        }
        const cfxSlider = document.getElementById(`${id}-cfx`);
        if (cfxSlider) {
            cfxSlider.oninput = (e) => setDeckCFX(id, parseFloat(e.target.value), !!(typeof flx4State !== 'undefined' && flx4State.smartCfx));
            cfxSlider.ondblclick = () => setDeckCFX(id, 0, !!(typeof flx4State !== 'undefined' && flx4State.smartCfx));
        }
        const gainSlider = document.getElementById(`${id}-gain`);
        gainSlider.oninput = (e) => {
            ensureAudioContext();
            if (decks[id].nodes && ctx) {
                decks[id].nodes.trimGain.gain.setTargetAtTime(parseFloat(e.target.value), ctx.currentTime, 0.02);
            }
        };
        gainSlider.ondblclick = () => {
            gainSlider.value = '1.0';
            ensureAudioContext();
            if (decks[id].nodes && ctx) {
                decks[id].nodes.trimGain.gain.setTargetAtTime(1.0, ctx.currentTime, 0.02);
            }
        };
        const volSlider = document.getElementById(`${id}-vol`);
        if (volSlider) {
            volSlider.oninput = (e) => setDeckChannelVolume(id, parseFloat(e.target.value));
            volSlider.ondblclick = () => setDeckChannelVolume(id, 1.0);
        }

        const waveCanvas = document.getElementById(`${id}-wave`);
        const zoomOutBtn = document.getElementById(`${id}-zoom-out`);
        const zoomValBtn = document.getElementById(`${id}-zoom-val`);
        const zoomInBtn = document.getElementById(`${id}-zoom-in`);
        const zoomFollowBtn = document.getElementById(`${id}-zoom-follow`);
        const wavePanSlider = document.getElementById(`${id}-wave-pan`);

        if (zoomOutBtn) {
            zoomOutBtn.onclick = () => {
                const d = decks[id];
                const curIdx = WAVE_ZOOM_STEPS.indexOf(d.waveZoom);
                const next = curIdx > 0 ? WAVE_ZOOM_STEPS[curIdx - 1] : 1;
                setDeckWaveZoom(d, next, getDeckPosition(d));
            };
        }
        if (zoomInBtn) {
            zoomInBtn.onclick = () => {
                const d = decks[id];
                const curIdx = WAVE_ZOOM_STEPS.indexOf(d.waveZoom);
                const next = (curIdx >= 0 && curIdx < WAVE_ZOOM_STEPS.length - 1) ? WAVE_ZOOM_STEPS[curIdx + 1] : 8;
                const dur = getDeckDuration(d);
                const anchor = (d.playing || d.manualPlay || d.autoSeg) ? getDeckPosition(d) : (getEffectiveOutroSec(d, dur) || getDeckPosition(d));
                setDeckWaveZoom(d, next, anchor);
            };
        }
        if (zoomValBtn) {
            zoomValBtn.onclick = () => {
                const d = decks[id];
                const curIdx = WAVE_ZOOM_STEPS.indexOf(d.waveZoom);
                const next = WAVE_ZOOM_STEPS[(curIdx + 1) % WAVE_ZOOM_STEPS.length];
                const dur = getDeckDuration(d);
                const anchor = (d.playing || d.manualPlay || d.autoSeg) ? getDeckPosition(d) : (getEffectiveOutroSec(d, dur) || getDeckPosition(d));
                setDeckWaveZoom(d, next, anchor);
            };
        }
        if (zoomFollowBtn) {
            zoomFollowBtn.onclick = () => {
                const d = decks[id];
                d.waveFollow = !d.waveFollow;
                zoomFollowBtn.classList.toggle('active', !!d.waveFollow);
                drawWaveform(d);
            };
        }
        if (wavePanSlider) {
            wavePanSlider.oninput = () => {
                const d = decks[id];
                const dur = getDeckDuration(d);
                if (!(dur > 0) || d.waveZoom <= 1.01) return;
                d.waveFollow = false;
                if (zoomFollowBtn) zoomFollowBtn.classList.remove('active');
                const span = dur / d.waveZoom;
                d.waveViewStart = parseFloat(wavePanSlider.value) * Math.max(0, dur - span);
                drawWaveform(d);
            };
        }

        waveCanvas.addEventListener('wheel', (e) => {
            const d = decks[id];
            const dur = getDeckDuration(d);
            if (!(dur > 0)) return;
            e.preventDefault();
            const vp = getWaveViewport(d, dur);
            const rect = waveCanvas.getBoundingClientRect();
            const frac = Math.max(0, Math.min(1, (e.clientX - rect.left) / Math.max(1, rect.width)));
            const anchorSec = vp.start + frac * vp.span;
            if (e.shiftKey || Math.abs(e.deltaX) > Math.abs(e.deltaY)) {
                if (d.waveZoom <= 1.01) return;
                d.waveFollow = false;
                if (zoomFollowBtn) zoomFollowBtn.classList.remove('active');
                const delta = (Math.abs(e.deltaX) > Math.abs(e.deltaY) ? e.deltaX : e.deltaY);
                d.waveViewStart = Math.max(0, Math.min(dur - vp.span, d.waveViewStart + (delta / 350) * vp.span));
                drawWaveform(d);
                return;
            }
            const curIdx = WAVE_ZOOM_STEPS.indexOf(d.waveZoom);
            let nextIdx = curIdx >= 0 ? curIdx : 0;
            if (e.deltaY < 0 && nextIdx < WAVE_ZOOM_STEPS.length - 1) nextIdx += 1;
            else if (e.deltaY > 0 && nextIdx > 0) nextIdx -= 1;
            d.waveFollow = WAVE_ZOOM_STEPS[nextIdx] <= 1;
            setDeckWaveZoom(d, WAVE_ZOOM_STEPS[nextIdx], anchorSec);
        }, { passive: false });

        const clampWaveCueSec = (d, marker, rawSec) => {
            const dur = getDeckDuration(d);
            if (!(dur > 0)) return 0;
            if (marker === 'in') {
                const effOut = getEffectiveOutroSec(d, dur);
                const maxIn = effOut > 8 ? Math.min(dur - 5.0, effOut - 4.0) : Math.max(0, dur - 8.0);
                return Math.max(0, Math.min(Math.max(0, maxIn), rawSec));
            }
            if (d.autoSeg && autoSession.active) {
                const curPos = getDeckPosition(d);
                const maxSec = Math.max(1.0, dur - 4.8);
                const minSec = Math.min(maxSec, curPos + 3.5);
                return Math.max(minSec, Math.min(maxSec, rawSec));
            }
            const minSec = Math.min(dur - 2.0, Math.max(5.0, (d.track && d.track.intro_trim ? d.track.intro_trim : 0) + 5.0));
            const maxSec = Math.max(minSec, dur - 1.5);
            return Math.max(minSec, Math.min(maxSec, rawSec));
        };
        const pointerCssXToSec = (canvas, e, dur) => {
            const rect = canvas.getBoundingClientRect();
            const frac = Math.max(0, Math.min(1, (e.clientX - rect.left) / Math.max(1, rect.width)));
            const vp = getWaveViewport(decks[id], dur);
            return { frac, sec: vp.start + frac * vp.span, vp, mouseCssX: e.clientX - rect.left, mouseCssY: e.clientY - rect.top, width: rect.width };
        };
        const detectNearCueMarker = (d, dur, info) => {
            const effIn = getEffectiveIntroSec(d, dur);
            const effOut = getEffectiveOutroSec(d, dur);
            const inViewIn = info.vp.span > 0 && effIn >= info.vp.start - 2 && effIn <= info.vp.end + 2;
            const inViewOut = effOut > 0 && info.vp.span > 0 && effOut >= info.vp.start - 2 && effOut <= info.vp.end + 2;
            const inCssX = inViewIn ? Math.max(4, Math.min(info.width - 4, ((effIn - info.vp.start) / info.vp.span) * info.width)) : -999;
            const outCssX = inViewOut ? Math.max(4, Math.min(info.width - 4, ((effOut - info.vp.start) / info.vp.span) * info.width)) : -999;
            const distIn = inViewIn ? Math.abs(info.mouseCssX - inCssX) : 9999;
            const distOut = inViewOut ? Math.abs(info.mouseCssX - outCssX) : 9999;
            const hitPad = (info.mouseCssY <= 24) ? 30 : 22;
            const outPad = (d.autoSeg && autoSession.active) ? 32 : hitPad;
            const leftEdgePad = (inCssX <= 16) ? 28 : hitPad;
            if (distIn <= leftEdgePad && distIn <= distOut) return { marker: 'in', sec: effIn };
            if (distOut <= outPad) return { marker: 'out', sec: effOut };
            return null;
        };

        let pendingPreviewDrag = null;
        waveCanvas.onpointerdown = (e) => {
            const d = decks[id];
            const dur = getDeckDuration(d);
            if (!d.track || !(dur > 0)) return;
            const info = pointerCssXToSec(waveCanvas, e, dur);
            let targetMarker = null;
            const hit = detectNearCueMarker(d, dur, info);
            if (hit) targetMarker = hit.marker;
            else if (e.altKey) targetMarker = 'in';
            else if (e.shiftKey) targetMarker = 'out';
            if (!targetMarker) {
                if (autoSession.active && !d.autoSeg) {
                    const effIn = getEffectiveIntroSec(d, dur);
                    const effOut = getEffectiveOutroSec(d, dur);
                    const autoMarker = (effOut > 0 && Math.abs(info.sec - effOut) <= Math.abs(info.sec - effIn)) ? 'out' : 'in';
                    pendingPreviewDrag = { clientX: e.clientX, marker: autoMarker, pointerId: e.pointerId };
                    try { waveCanvas.setPointerCapture(e.pointerId); } catch (_) {}
                } else if (autoSession.active && d.autoSeg) {
                    pendingPreviewDrag = { clientX: e.clientX, marker: 'out', pointerId: e.pointerId };
                    try { waveCanvas.setPointerCapture(e.pointerId); } catch (_) {}
                }
                return;
            }

            e.preventDefault();
            pendingPreviewDrag = null;
            cueDragState.active = true;
            cueDragState.marker = targetMarker;
            cueDragState.deckId = id;
            cueDragState.hoveredDeck = id;
            cueDragState.hoveredMarker = targetMarker;
            cueDragState.pointerId = e.pointerId;
            cueDragState.moved = true;
            const val = clampWaveCueSec(d, targetMarker, info.sec);
            if (targetMarker === 'in') d.track.intro_trim = val;
            else d.track.outro_start = val;
            waveCanvas.style.cursor = 'ew-resize';
            try { waveCanvas.setPointerCapture(e.pointerId); } catch (_) {}
        };

        waveCanvas.onpointermove = (e) => {
            const d = decks[id];
            const dur = getDeckDuration(d);
            if (!d.track || !(dur > 0)) {
                waveCanvas.style.cursor = 'default';
                return;
            }
            const info = pointerCssXToSec(waveCanvas, e, dur);
            if (pendingPreviewDrag && !cueDragState.active) {
                if (Math.abs(e.clientX - pendingPreviewDrag.clientX) >= 4) {
                    cueDragState.active = true;
                    cueDragState.marker = pendingPreviewDrag.marker;
                    cueDragState.deckId = id;
                    cueDragState.hoveredDeck = id;
                    cueDragState.hoveredMarker = pendingPreviewDrag.marker;
                    cueDragState.pointerId = pendingPreviewDrag.pointerId;
                    cueDragState.moved = true;
                    pendingPreviewDrag = null;
                } else {
                    return;
                }
            }
            if (cueDragState.active && cueDragState.deckId === id) {
                const val = clampWaveCueSec(d, cueDragState.marker, info.sec);
                if (cueDragState.marker === 'in') d.track.intro_trim = val;
                else d.track.outro_start = val;
                cueDragState.moved = true;
                waveCanvas.style.cursor = 'ew-resize';
                return;
            }
            const hit = detectNearCueMarker(d, dur, info);
            cueDragState.hoveredDeck = hit ? id : (cueDragState.hoveredDeck === id ? null : cueDragState.hoveredDeck);
            cueDragState.hoveredMarker = hit ? hit.marker : (cueDragState.hoveredDeck === id ? cueDragState.hoveredMarker : null);
            waveCanvas.style.cursor = hit ? 'ew-resize' : ((autoSession.active && !d.autoSeg) ? 'grab' : (autoSession.active ? 'default' : 'pointer'));
            if (hit && hit.marker === 'in') {
                waveCanvas.title = `Glisser pour adapter la barre verte Mix-In (${fmtTime(hit.sec)}) · Molette pour zoomer`;
            } else if (hit && hit.marker === 'out') {
                waveCanvas.title = `Glisser pour adapter la barre jaune Mix-Out (${fmtTime(hit.sec)}) · Molette pour zoomer`;
            } else {
                waveCanvas.title = (autoSession.active && !d.autoSeg)
                    ? 'Glisser (ou Alt+Clic) pour placer la barre verte Mix-In · Shift+Clic pour barre jaune · Molette pour zoomer'
                    : (autoSession.active
                        ? 'Molette pour zoomer · Glisser barre verte (Mix-In) ou jaune (Mix-Out)'
                        : 'Clic pour naviguer · Molette pour zoomer · Glisser barre verte (Alt+Clic) ou jaune (Shift+Clic)');
            }
        };

        const finishCueDrag = (e) => {
            if (pendingPreviewDrag && !cueDragState.active) {
                try { if (pendingPreviewDrag.pointerId !== null) waveCanvas.releasePointerCapture(pendingPreviewDrag.pointerId); } catch (_) {}
                pendingPreviewDrag = null;
            }
            if (!cueDragState.active || cueDragState.deckId !== id) return;
            const d = decks[id];
            const marker = cueDragState.marker;
            const dur = getDeckDuration(d);
            if (d.track && dur > 0) {
                const info = pointerCssXToSec(waveCanvas, e, dur);
                const finalSec = clampWaveCueSec(d, marker, info.sec);
                d.suppressNextWaveClickUntil = performance.now() + 200;

                const isAutoActiveSeg = !!(d.autoSeg && autoSession.active && autoSession.currentSeg && d.autoSeg.idx === autoSession.currentSeg.idx);
                if (marker === 'in') {
                    d.track.intro_trim = finalSec;
                    d.track.userCueIn = true;
                    d.track.user_cue_in = true;
                    saveTrackCue(d.track, { intro_trim: finalSec });
                    if (!autoSession.active && !isDeckPlaying(d)) {
                        d.manualOffset = finalSec;
                        if (d.audio.readyState >= 1) d.audio.currentTime = finalSec;
                    } else if (autoSession.active && !d.autoSeg && d.track.path) {
                        applyAutoNextCueOverride(d.track.path, { intro_trim: finalSec });
                    }
                } else {
                    d.track.outro_start = finalSec;
                    let rawOutroToSave = finalSec;
                    if (isAutoActiveSeg && d.autoSeg.meta && !(d.autoSeg.meta.handoff_sec > 0)) {
                        const m = d.autoSeg.meta;
                        const trimBase = (typeof m.start_trim_sec === 'number' ? m.start_trim_sec : (m.intro_trim || 0));
                        const entryOff = (typeof m.chunk_intro_sec === 'number' ? m.chunk_intro_sec : 0);
                        rawOutroToSave = Math.max(15, trimBase + Math.max(0, finalSec - entryOff));
                    }
                    saveTrackCue(d.track, { outro_start: rawOutroToSave });

                    if (isAutoActiveSeg) {
                        const m = d.autoSeg.meta || {};
                        const maxTrigger = (m.handoff_sec > 0) ? (dur - 4.4) : (d.autoSeg.duration - 4.4);
                        if (finalSec < maxTrigger) {
                            d.autoSeg.pinnedOutroSec = finalSec;
                            triggerPixelAutoMixNow('', finalSec);
                        }
                    } else if (autoSession.active && !d.autoSeg && d.track.path) {
                        applyAutoNextCueOverride(d.track.path, { outro_start: finalSec });
                    }
                }
            }
            try { if (cueDragState.pointerId !== null) waveCanvas.releasePointerCapture(cueDragState.pointerId); } catch (_) {}
            cueDragState.active = false;
            cueDragState.marker = null;
            cueDragState.deckId = null;
            cueDragState.pointerId = null;
        };
        waveCanvas.onpointerup = finishCueDrag;
        waveCanvas.onpointercancel = finishCueDrag;
        waveCanvas.onpointerleave = () => {
            if (!cueDragState.active && cueDragState.hoveredDeck === id) {
                cueDragState.hoveredDeck = null;
                cueDragState.hoveredMarker = null;
            }
        };

        waveCanvas.onclick = (e) => {
            const d = decks[id];
            if (d.suppressNextWaveClickUntil && performance.now() < d.suppressNextWaveClickUntil) return;
            if (autoSession.active) return;
            const dur = getDeckDuration(d);
            if (!dur) return;
            const info = pointerCssXToSec(waveCanvas, e, dur);
            seekManualDeck(id, info.sec);
        };
    }

    document.querySelectorAll('.fx-btn').forEach(btn => {
        btn.onclick = () => toggleEffect(btn.dataset.deck, btn.dataset.fx);
    });
    document.getElementById('crossfader').oninput = (e) => {
        ensureAudioContext();
        updateCrossfaderGain(e.target.value);
    };
    const xfCurveEl = document.getElementById('xf-curve');
    if (xfCurveEl) {
        const savedCurve = localStorage.getItem('pixel_dj_xf_curve');
        if (savedCurve && Array.from(xfCurveEl.options).some(o => o.value === savedCurve)) {
            xfCurveEl.value = savedCurve;
        }
        xfCurveEl.onchange = () => {
            localStorage.setItem('pixel_dj_xf_curve', xfCurveEl.value);
            ensureAudioContext();
            updateCrossfaderGain(document.getElementById('crossfader').value);
        };
    }

    // Wire Center Mixer Compact Tabs (Mix Auto vs Casque PFL)
    const tabBtnMix = document.getElementById('tab-btn-mix');
    const tabBtnCue = document.getElementById('tab-btn-cue');
    const paneMix = document.getElementById('mixer-pane-mix');
    const paneCue = document.getElementById('mixer-pane-cue');
    const setMixerTab = (tab) => {
        const isCue = tab === 'cue';
        if (tabBtnMix) tabBtnMix.classList.toggle('active', !isCue);
        if (tabBtnCue) tabBtnCue.classList.toggle('active', isCue);
        if (paneMix) paneMix.classList.toggle('hidden', isCue);
        if (paneCue) paneCue.classList.toggle('hidden', !isCue);
        localStorage.setItem('pixel_dj_mixer_tab', isCue ? 'cue' : 'mix');
    };
    if (tabBtnMix && tabBtnCue) {
        setMixerTab(localStorage.getItem('pixel_dj_mixer_tab') || 'mix');
        tabBtnMix.onclick = () => setMixerTab('mix');
        tabBtnCue.onclick = () => setMixerTab('cue');
    }

    // Wire Master & Headphone (Canaux 1-2 / 3-4) Audio Routing Controls
    const audioShortcutBtn = document.getElementById('audio-cards-btn');
    if (audioShortcutBtn) {
        audioShortcutBtn.onclick = async () => {
            const panel = document.getElementById('console-decks-panel');
            if (panel && panel.classList.contains('collapsed')) {
                const colBtn = document.getElementById('console-collapse-btn');
                if (colBtn) colBtn.click();
            }
            setMixerTab('cue');
            await unlockBrowserAudioDeviceLabels();
            await refreshAudioOutputDevices();
            if (paneCue) paneCue.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
        };
    }
    const masterSinkEl = document.getElementById('master-sink-select');
    if (masterSinkEl) {
        masterSinkEl.onchange = async () => {
            cueState.masterTarget = masterSinkEl.value || '__default__';
            localStorage.setItem('pixel_dj_master_sink', cueState.masterTarget);
            localStorage.setItem('pixel_dj_audio_configured', '1');
            await unlockBrowserAudioDeviceLabels();
            ensureAudioContext();
            await applyCueRouting(true);
        };
    }
    const cueSinkEl = document.getElementById('cue-sink-select');
    if (cueSinkEl) {
        cueSinkEl.onchange = async () => {
            cueState.sinkId = cueSinkEl.value || '';
            localStorage.setItem('pixel_dj_cue_sink', cueState.sinkId);
            localStorage.setItem('pixel_dj_audio_configured', '1');
            await unlockBrowserAudioDeviceLabels();
            ensureAudioContext();
            await applyCueRouting(true);
        };
    }
    const flx4QuadPresetBtn = document.getElementById('flx4-quad-preset-btn');
    if (flx4QuadPresetBtn) {
        flx4QuadPresetBtn.onclick = async () => {
            cueState.masterTarget = 'flx4_ch12';
            cueState.sinkId = 'flx4_ch34';
            localStorage.setItem('pixel_dj_master_sink', 'flx4_ch12');
            localStorage.setItem('pixel_dj_cue_sink', 'flx4_ch34');
            localStorage.setItem('pixel_dj_audio_configured', '1');
            await unlockBrowserAudioDeviceLabels();
            await refreshAudioOutputDevices();
            ensureAudioContext();
            await applyCueRouting(true);
        };
    }
    const cueRefreshEl = document.getElementById('cue-refresh-btn');
    if (cueRefreshEl) {
        cueRefreshEl.onclick = async () => {
            await unlockBrowserAudioDeviceLabels();
            await refreshAudioOutputDevices();
            if (ctx) await applyCueRouting(false);
        };
    }
    const cueVolEl = document.getElementById('cue-vol');
    if (cueVolEl) {
        cueVolEl.oninput = () => {
            cueState.vol = parseFloat(cueVolEl.value || '0.85');
            const lbl = document.getElementById('cue-vol-val');
            if (lbl) lbl.textContent = `${Math.round(cueState.vol * 100)}%`;
            ensureAudioContext();
            if (cueState.cueVolGain && ctx) {
                cueState.cueVolGain.gain.setTargetAtTime(cueState.vol, ctx.currentTime, 0.02);
            }
        };
        cueVolEl.onchange = () => {
            postBackendAudioRouting(cueState.masterTarget, cueState.sinkId, true, true);
        };
    }
    const cueMixEl = document.getElementById('cue-mix');
    if (cueMixEl) {
        cueMixEl.oninput = () => {
            cueState.mix = parseFloat(cueMixEl.value || '0');
            const lbl = document.getElementById('cue-mix-val');
            if (lbl) {
                const mPct = Math.round(cueState.mix * 100);
                lbl.textContent = mPct <= 2 ? '100% PFL' : (mPct >= 98 ? '100% MASTER' : `${100 - mPct}/${mPct}`);
            }
            ensureAudioContext();
            updateCueDeckGains();
        };
        cueMixEl.onchange = () => {
            postBackendAudioRouting(cueState.masterTarget, cueState.sinkId, true, true);
        };
    }
    const preSeekEl = document.getElementById('lib-prelisten-seek');
    if (preSeekEl) {
        preSeekEl.onpointerdown = () => { cueState.libSeeking = true; };
        preSeekEl.onchange = () => { cueState.libSeeking = false; };
        preSeekEl.onpointerup = () => { cueState.libSeeking = false; };
        preSeekEl.oninput = () => {
            if (cueState.libAudio && Number.isFinite(parseFloat(preSeekEl.value))) {
                cueState.libAudio.currentTime = parseFloat(preSeekEl.value);
            }
        };
    }
    const preIntroEl = document.getElementById('lib-prelisten-intro');
    if (preIntroEl) {
        preIntroEl.onclick = () => {
            if (cueState.libAudio && cueState.libTrack) {
                cueState.libAudio.currentTime = Math.max(0, cueState.libTrack.intro_trim || 0);
            }
        };
    }
    const preDropEl = document.getElementById('lib-prelisten-drop');
    if (preDropEl) {
        preDropEl.onclick = () => {
            if (cueState.libAudio && cueState.libTrack) {
                const d = cueState.libAudio.duration || cueState.libTrack.duration || 0;
                if (d > 0) cueState.libAudio.currentTime = d * 0.40;
            }
        };
    }
    const preOutroEl = document.getElementById('lib-prelisten-outro');
    if (preOutroEl) {
        preOutroEl.onclick = () => {
            if (cueState.libAudio && cueState.libTrack) {
                const d = cueState.libAudio.duration || cueState.libTrack.duration || 0;
                const outro = cueState.libTrack.outro_start > 0 ? cueState.libTrack.outro_start : Math.max(0, d - 25);
                cueState.libAudio.currentTime = outro;
            }
        };
    }
    const preStopEl = document.getElementById('lib-prelisten-stop');
    if (preStopEl) preStopEl.onclick = stopLibraryPrelisten;
    if (navigator.mediaDevices && navigator.mediaDevices.addEventListener) {
        navigator.mediaDevices.addEventListener('devicechange', () => refreshAudioOutputDevices());
    }
    document.querySelectorAll('.xf-presets button').forEach(b => {
        b.onclick = () => {
            ensureAudioContext();
            document.getElementById('crossfader').value = b.dataset.xf;
            updateCrossfaderGain(b.dataset.xf);
        };
    });
    const manualBtn = document.getElementById('manual-mode-btn');
    if (manualBtn) {
        manualBtn.onclick = async () => {
            if (autoDJ || autoSession.active || autoSession.starting) {
                await stopPixelAutoSession(true, true);
            }
            ensureAudioContext();
            updateCrossfaderGain(document.getElementById('crossfader').value);
            syncModeButtons();
        };
    }
    const toggleQueueBtn = document.getElementById('toggle-queue-btn');
    if (toggleQueueBtn) {
        toggleQueueBtn.onclick = () => {
            queuePanelVisible = !queuePanelVisible;
            renderAutoQueueBar();
        };
    }
    const queueHideBtn = document.getElementById('queue-hide-btn');
    if (queueHideBtn) {
        queueHideBtn.onclick = () => {
            queuePanelVisible = false;
            renderAutoQueueBar();
        };
    }
    const toggleDualBtn = document.getElementById('toggle-dual-btn');
    if (toggleDualBtn) {
        toggleDualBtn.onclick = () => {
            const isAuto = !!(autoDJ || autoSession.active || autoSession.starting);
            if (isAuto) return;
            dualPanelManualPref = !dualPanelManualPref;
            syncModeButtons();
            if (dualPanelManualPref) drawDualScrollingWaveform();
        };
    }
    const toggleWideWavesBtn = document.getElementById('toggle-wide-waves-btn');
    if (toggleWideWavesBtn) {
        toggleWideWavesBtn.onclick = () => {
            wideWavesPref = !wideWavesPref;
            localStorage.setItem('pixel_dj_wide_waves', wideWavesPref ? '1' : '0');
            syncWideWavesLayout();
            drawWaveform(decks.a);
            drawWaveform(decks.b);
        };
    }
    const nudgeBackBtn = document.getElementById('nudge-b-back');
    if (nudgeBackBtn) {
        nudgeBackBtn.onclick = (e) => nudgeDeckPhase('b', e.shiftKey ? -0.003 : -0.010);
    }
    const nudgeFwdBtn = document.getElementById('nudge-b-fwd');
    if (nudgeFwdBtn) {
        nudgeFwdBtn.onclick = (e) => nudgeDeckPhase('b', e.shiftKey ? 0.003 : 0.010);
    }
    const alignBtn = document.getElementById('align-b-to-a-btn');
    if (alignBtn) {
        alignBtn.onclick = () => alignDeckPhaseOnly('b', 'a');
    }
    const dualWaveCanvas = document.getElementById('dual-scroll-wave');
    if (dualWaveCanvas) {
        let draggingDual = false;
        let lastDragX = 0;
        let lastJogSwapMs = 0;
        dualWaveCanvas.addEventListener('pointerdown', (e) => {
            if (autoSession.active) return;
            const targetId = (activeMasterDeck === 'b') ? 'a' : 'b';
            if (!decks[targetId].track) return;
            draggingDual = true;
            lastDragX = e.clientX;
            dualWaveCanvas.setPointerCapture(e.pointerId);
        });
        dualWaveCanvas.addEventListener('pointermove', (e) => {
            if (!draggingDual || autoSession.active) return;
            const nowMs = performance.now();
            const dx = e.clientX - lastDragX;
            if (Math.abs(dx) < 2) return;
            const targetId = (activeMasterDeck === 'b') ? 'a' : 'b';
            const d = decks[targetId];
            if (d.manualPlay && (nowMs - lastJogSwapMs) < 45) return;
            lastDragX = e.clientX;
            lastJogSwapMs = nowMs;
            const rect = dualWaveCanvas.getBoundingClientRect();
            const windowSec = Math.max(4, parseFloat((document.getElementById('dual-zoom-select') && document.getElementById('dual-zoom-select').value) || '10'));
            const deltaSec = -(dx / Math.max(200, rect.width)) * windowSec * getDeckRate(d);
            nudgeDeckPhase(targetId, deltaSec);
        });
        dualWaveCanvas.addEventListener('pointerup', () => { draggingDual = false; });
        dualWaveCanvas.addEventListener('pointercancel', () => { draggingDual = false; });
    }
    const dualViewSel = document.getElementById('dual-view-mode');
    if (dualViewSel) dualViewSel.onchange = drawDualScrollingWaveform;
    const dualZoomSel = document.getElementById('dual-zoom-select');
    if (dualZoomSel) dualZoomSel.onchange = drawDualScrollingWaveform;

    const inputNormSel = document.getElementById('input-norm-select');
    if (inputNormSel) {
        const savedNorm = localStorage.getItem('pixel_dj_input_norm');
        if (savedNorm && Array.from(inputNormSel.options).some(o => o.value === savedNorm)) {
            inputNormSel.value = savedNorm;
        }
        applyAllInputNorm();
        inputNormSel.onchange = () => {
            localStorage.setItem('pixel_dj_input_norm', inputNormSel.value);
            ensureAudioContext();
            applyAllInputNorm();
        };
    }

    function updateConsoleCompactSummary() {
        const sumEl = document.getElementById('console-compact-summary');
        if (!sumEl) return;
        const fmtDeck = (label, d) => {
            if (!d || !d.track) return `${label}: —`;
            const t = (d.track.title || 'Piste').slice(0, 26);
            const bpm = d.track.bpm > 0 ? ` (${d.track.bpm.toFixed(1)} BPM)` : '';
            return `${label}: ${t}${bpm}`;
        };
        if (!decks.a.track && !decks.b.track) {
            sumEl.textContent = 'Aucune piste chargée';
            return;
        }
        sumEl.textContent = `${fmtDeck('A', decks.a)}  ·  ${fmtDeck('B', decks.b)}`;
    }

    const consolePanelEl = document.getElementById('console-decks-panel');
    const consoleCollapseBtn = document.getElementById('console-collapse-btn');
    const setConsoleCollapsed = (collapsed) => {
        if (!consolePanelEl || !consoleCollapseBtn) return;
        consolePanelEl.classList.toggle('collapsed', !!collapsed);
        consoleCollapseBtn.textContent = collapsed ? '▼ Déplier' : '▲ Réduire';
        localStorage.setItem('pixel_dj_console_collapsed', collapsed ? '1' : '0');
        updateConsoleCompactSummary();
        if (!collapsed) {
            drawWaveform(decks.a);
            drawWaveform(decks.b);
            drawDualScrollingWaveform();
        }
    };
    if (consoleCollapseBtn && consolePanelEl) {
        setConsoleCollapsed(localStorage.getItem('pixel_dj_console_collapsed') === '1');
        consoleCollapseBtn.onclick = () => setConsoleCollapsed(!consolePanelEl.classList.contains('collapsed'));
        const cTitleGroup = consolePanelEl.querySelector('.console-title-group');
        if (cTitleGroup) {
            cTitleGroup.onclick = (e) => {
                if (e.target.closest('button, select')) return;
                setConsoleCollapsed(!consolePanelEl.classList.contains('collapsed'));
            };
        }
    }

    const dualPanelEl = document.getElementById('dual-scroll-panel');
    const dualCollapseBtn = document.getElementById('dual-collapse-btn');
    const setDualCollapsed = (collapsed) => {
        if (!dualPanelEl || !dualCollapseBtn) return;
        dualPanelEl.classList.toggle('collapsed', !!collapsed);
        dualCollapseBtn.textContent = collapsed ? '▼ Déplier' : '▲ Réduire';
        localStorage.setItem('pixel_dj_dual_collapsed', collapsed ? '1' : '0');
        drawDualScrollingWaveform();
    };
    if (dualCollapseBtn && dualPanelEl) {
        setDualCollapsed(localStorage.getItem('pixel_dj_dual_collapsed') === '1');
        dualCollapseBtn.onclick = () => setDualCollapsed(!dualPanelEl.classList.contains('collapsed'));
        const titleGroup = dualPanelEl.querySelector('.dual-title-group');
        if (titleGroup) {
            titleGroup.onclick = (e) => {
                if (e.target.closest('button, select')) return;
                setDualCollapsed(!dualPanelEl.classList.contains('collapsed'));
            };
        }
    }

    document.getElementById('master-vol').oninput = (e) => {
        if (masterGain && ctx) masterGain.gain.setTargetAtTime(parseFloat(e.target.value), ctx.currentTime, 0.02);
    };
    document.getElementById('swap-master-btn').onclick = () => {
        activeMasterDeck = activeMasterDeck === 'a' ? 'b' : 'a';
        updateMasterIndicator();
        renderLibraryRows();
    };
    const transModeSel = document.getElementById('transition-mode');
    if (transModeSel) {
        if (Array.from(transModeSel.options).some(o => o.value === manualTransitionPref)) {
            transModeSel.value = manualTransitionPref;
        }
        transModeSel.onchange = () => {
            if (!autoDJ && !autoSession.active && !autoSession.starting) {
                manualTransitionPref = transModeSel.value;
                localStorage.setItem('pixel_dj_manual_trans', manualTransitionPref);
            }
        };
    }
    document.getElementById('transition-dur').oninput = (e) => {
        document.getElementById('transition-dur-val').textContent = `${e.target.value} s`;
    };
    document.getElementById('mix-now-btn').onclick = () => {
        if (autoSession.active) triggerPixelAutoMixNow();
        else triggerMixNow();
    };
    const qMixBtn = document.getElementById('queue-mix-now-btn');
    if (qMixBtn) {
        qMixBtn.onclick = () => {
            if (autoSession.active) triggerPixelAutoMixNow();
        };
    }
    const discToggle = document.getElementById('concierto-toggle');
    if (discToggle) {
        discToggle.onchange = async () => {
            if (!autoSession.active || !autoSession.sessionId) {
                renderAutoQueueBar();
                return;
            }
            try {
                const res = await fetch('/api/dj/auto_session/mode', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({
                        session_id: autoSession.sessionId,
                        concierto: !!discToggle.checked,
                    }),
                });
                const data = await res.json();
                if (res.ok && data.queue) updateAutoQueue(data.queue);
            } catch (_) {}
        };
    }

    const shortMixToggle = document.getElementById('short-mix-toggle');
    if (shortMixToggle) {
        shortMixToggle.checked = localStorage.getItem('pixel_dj_short_mix') === '1';
        shortMixToggle.onchange = async () => {
            const enabled = !!shortMixToggle.checked;
            localStorage.setItem('pixel_dj_short_mix', enabled ? '1' : '0');
            if (!autoSession.active || !autoSession.sessionId) {
                renderAutoQueueBar();
                return;
            }
            const curSeg = autoSession.currentSeg;
            const curIdx = curSeg ? curSeg.idx : 0;
            const remaining = curSeg && ctx ? (curSeg.endCtxTime - ctx.currentTime) : 0;
            const targetIdx = curIdx + 1;
            const rerenderNext = remaining > 18.0;
            if (rerenderNext) {
                invalidatePreloadedFrom(targetIdx);
            }
            const label = document.getElementById('auto-dj-label');
            if (label && autoSession.queue && Array.isArray(autoSession.queue.tracks)) {
                label.textContent = enabled
                    ? `AUTO-DJ : MIX COURTS (${autoSession.queue.tracks.length} titres)`
                    : `AUTO-DJ : PIXEL (${autoSession.queue.tracks.length} titres)`;
            }
            try {
                const res = await fetch('/api/dj/auto_session/mode', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({
                        session_id: autoSession.sessionId,
                        short_mix: enabled,
                        target_idx: targetIdx,
                        rerender_next: rerenderNext,
                    }),
                });
                const data = await res.json();
                if (res.ok && data.rerendered_from >= 1) {
                    autoSession.nextFetchIdx = Math.min(autoSession.nextFetchIdx, data.rerendered_from);
                }
                if (res.ok && data.queue) updateAutoQueue(data.queue);
            } catch (_) {}
        };
    }

    document.querySelectorAll('.director-energy-btn').forEach((btn) => {
        btn.addEventListener('click', async () => {
            const energy = btn.dataset.energy || 'auto';
            document.querySelectorAll('.director-energy-btn').forEach((b) => b.classList.toggle('active', b === btn));
            if (!autoSession.active || !autoSession.sessionId) return;
            try {
                const res = await fetch('/api/dj/director/command', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({
                        session_id: autoSession.sessionId,
                        energy_direction: energy,
                        rerender_next: true,
                    }),
                });
                const data = await res.json();
                if (res.ok && data.target_idx >= 1) {
                    delete autoSession.preloaded[data.target_idx];
                    autoSession.nextFetchIdx = Math.min(autoSession.nextFetchIdx, data.target_idx);
                }
                if (res.ok && data.queue) updateAutoQueue(data.queue);
            } catch (_) {}
        });
    });

    document.getElementById('auto-dj-btn').onclick = () => {
        if (autoDJ || autoSession.active || autoSession.starting) {
            stopPixelAutoSession(true, true);
        } else {
            startPixelAutoSession();
        }
    };

    document.getElementById('headless-auto-btn').onclick = async () => {
        const folder = document.getElementById('folder-select').value;
        const concierto = !!(document.getElementById('concierto-toggle') && document.getElementById('concierto-toggle').checked);
        const shortMix = !!(document.getElementById('short-mix-toggle') && document.getElementById('short-mix-toggle').checked);
        let prefix = concierto ? 'lance Concierto Discoteque' : 'lance un mix';
        if (shortMix) prefix += ' mix court';
        const q = (folder && folder !== '__all__') ? `${prefix} avec ${folder}` : prefix;
        const res = await fetch('/api/dj/auto_headless', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ query: q }),
        });
        const data = await res.json();
        alert(res.ok ? `🎧 ${data.message} (${q})` : `Erreur : ${data.error}`);
    };

    document.getElementById('rec-btn').onclick = toggleRecording;
    document.getElementById('yt-modal-btn').onclick = () => openYouTubeModal();
    document.getElementById('yt-close-btn').onclick = () => document.getElementById('yt-modal').classList.add('hidden');
    document.getElementById('folder-select').onchange = async () => {
        const folder = document.getElementById('folder-select').value;
        localStorage.setItem('pixel_dj_folder', folder);
        await loadLibrary();
        if (autoSession.active && autoSession.sessionId) {
            switchAutoSessionFolder(folder);
        } else if (autoSession.starting) {
            startPixelAutoSession();
        }
    };
    document.getElementById('search-input').oninput = loadLibrary;
    document.getElementById('refresh-lib-btn').onclick = async () => {
        await loadFolders();
        await loadLibrary();
    };
    const browseDirBtn = document.getElementById('browse-dir-btn');
    if (browseDirBtn) browseDirBtn.onclick = openDirBrowser;
    const dirCloseBtn = document.getElementById('dir-close-btn');
    if (dirCloseBtn) dirCloseBtn.onclick = () => document.getElementById('dir-browser-modal').classList.add('hidden');
    const dirUpBtn = document.getElementById('dir-up-btn');
    if (dirUpBtn) {
        dirUpBtn.onclick = () => {
            if (dirBrowserState.parent) browseDirectory(dirBrowserState.parent);
        };
    }
    const dirGoBtn = document.getElementById('dir-go-btn');
    const dirPathInput = document.getElementById('dir-path-input');
    if (dirGoBtn && dirPathInput) {
        dirGoBtn.onclick = () => browseDirectory(dirPathInput.value);
        dirPathInput.onkeydown = (e) => {
            if (e.key === 'Enter') browseDirectory(dirPathInput.value);
        };
    }
    const dirSelectBtn = document.getElementById('dir-select-btn');
    if (dirSelectBtn) {
        dirSelectBtn.onclick = async () => {
            const chosen = (dirPathInput && dirPathInput.value.trim()) || dirBrowserState.current;
            if (!chosen) return;
            try {
                const res = await fetch('/api/dj/sources', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({ path: chosen }),
                });
                const data = await res.json();
                if (!res.ok) throw new Error(data.error || 'Impossible d\'ajouter ce répertoire');
                const resolvedPath = data.path || chosen;
                localStorage.setItem('pixel_dj_folder', resolvedPath);
                await loadFolders();
                const sel = document.getElementById('folder-select');
                if (sel) sel.value = resolvedPath;
                document.getElementById('dir-browser-modal').classList.add('hidden');
                await loadLibrary();
                if (autoSession.active && autoSession.sessionId) {
                    switchAutoSessionFolder(resolvedPath);
                } else if (autoSession.starting) {
                    startPixelAutoSession();
                }
            } catch (err) {
                alert(err.message || err);
            }
        };
    }

    let folderAnalyzePollTimer = null;
    let lastAnalyzeRefreshCount = -1;

    function updateFolderAnalyzeUI(st) {
        const bar = document.getElementById('folder-analyze-bar');
        const txt = document.getElementById('analyze-progress-text');
        const fill = document.getElementById('analyze-progress-fill');
        const startBtn = document.getElementById('analyze-folder-btn');
        const stopBtn = document.getElementById('analyze-stop-btn');
        if (!bar || !txt || !fill || !startBtn) return;

        if (!st || (!st.running && !st.finished && !st.total)) {
            bar.classList.add('hidden');
            startBtn.disabled = false;
            return;
        }

        bar.classList.remove('hidden');
        const total = st.total || 0;
        const done = st.done || 0;
        const pct = total > 0 ? Math.min(100, Math.round((done / total) * 100)) : 0;
        fill.style.width = `${pct}%`;

        if (st.running) {
            startBtn.disabled = true;
            startBtn.textContent = `🔬 Analyse (${done}/${total || '?'})`;
            if (stopBtn) stopBtn.classList.remove('hidden');
            const curName = st.current_title ? ` · ${st.current_title}` : '';
            txt.textContent = `🔬 Analyse douce [${st.folder || 'Dossier'}${st.force ? ' · FORCÉE' : ''}] : ${done}/${total} (${st.analyzed || 0} calculées, ${st.skipped || 0} en cache)${curName}`;
        } else {
            startBtn.disabled = false;
            startBtn.textContent = '🔬 Analyser dossier';
            if (stopBtn) stopBtn.classList.add('hidden');
            txt.textContent = `✅ ${st.message || `Terminé : ${done}/${total} pistes`}`;
        }
    }

    async function pollFolderAnalyzeStatus() {
        try {
            const res = await fetch('/api/dj/analyze_folder/status');
            if (!res.ok) return;
            const st = await res.json();
            updateFolderAnalyzeUI(st);

            const analyzedCount = st.analyzed || 0;
            if (st.running) {
                if (analyzedCount > 0 && analyzedCount !== lastAnalyzeRefreshCount && analyzedCount % 4 === 0) {
                    lastAnalyzeRefreshCount = analyzedCount;
                    loadLibrary();
                }
                if (!folderAnalyzePollTimer) {
                    folderAnalyzePollTimer = setInterval(pollFolderAnalyzeStatus, 1600);
                }
            } else {
                if (folderAnalyzePollTimer) {
                    clearInterval(folderAnalyzePollTimer);
                    folderAnalyzePollTimer = null;
                }
                if (st.finished && (st.analyzed > 0 || lastAnalyzeRefreshCount >= 0)) {
                    lastAnalyzeRefreshCount = -1;
                    loadLibrary();
                }
            }
        } catch (_) {}
    }

    const analyzeFolderBtn = document.getElementById('analyze-folder-btn');
    if (analyzeFolderBtn) {
        analyzeFolderBtn.onclick = async () => {
            const folder = document.getElementById('folder-select').value;
            const force = !!(document.getElementById('force-reanalyze-chk') && document.getElementById('force-reanalyze-chk').checked);
            try {
                analyzeFolderBtn.disabled = true;
                lastAnalyzeRefreshCount = 0;
                const res = await fetch('/api/dj/analyze_folder', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({ folder, force }),
                });
                const data = await res.json();
                if (!res.ok) {
                    alert(data.error || 'Impossible de lancer l\'analyse du dossier');
                    analyzeFolderBtn.disabled = false;
                    return;
                }
                if (data.job) updateFolderAnalyzeUI(data.job);
                if (!folderAnalyzePollTimer) {
                    folderAnalyzePollTimer = setInterval(pollFolderAnalyzeStatus, 1600);
                }
            } catch (err) {
                analyzeFolderBtn.disabled = false;
                alert(`Erreur analyse dossier : ${err.message || err}`);
            }
        };
    }

    const analyzeStopBtn = document.getElementById('analyze-stop-btn');
    if (analyzeStopBtn) {
        analyzeStopBtn.onclick = async () => {
            await fetch('/api/dj/analyze_folder/stop', { method: 'POST' }).catch(() => {});
        };
    }

    document.getElementById('yt-save-creds-btn').onclick = async () => {
        const cid = document.getElementById('yt-client-id').value;
        const csec = document.getElementById('yt-client-secret').value;
        const res = await fetch('/api/dj/youtube/config', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ client_id: cid, client_secret: csec }),
        });
        const data = await res.json();
        if (!res.ok) alert(data.error);
        else loadRecordingsModal();
    };
    document.getElementById('yt-connect-btn').onclick = async () => {
        const res = await fetch('/api/dj/youtube/auth');
        const data = await res.json();
        if (res.ok && data.auth_url) window.open(data.auth_url, '_blank', 'width=560,height=680');
        else alert(data.error || 'Erreur auth YouTube');
    };
    document.getElementById('yt-publish-btn').onclick = async () => {
        const recId = document.getElementById('pub-rec-select').value;
        if (!recId) { alert('Aucun enregistrement sélectionné'); return; }
        const logEl = document.getElementById('yt-publish-log');
        const btn = document.getElementById('yt-publish-btn');
        btn.disabled = true;
        logEl.textContent = '⏳ Génération de la vidéo MP4 HD + upload vers YouTube en cours...';
        try {
            const res = await fetch('/api/dj/youtube/publish', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({
                    recording_id: recId,
                    title: document.getElementById('pub-title').value,
                    description: document.getElementById('pub-desc').value,
                    privacy: document.getElementById('pub-privacy').value,
                }),
            });
            const data = await res.json();
            if (res.ok) {
                logEl.innerHTML = `✅ Publié sur YouTube : <a href="${escapeHtml(data.youtube_url)}" target="_blank" style="color:#22d3ee;">${escapeHtml(data.youtube_url)}</a>`;
                loadRecordingsModal(recId);
            } else {
                logEl.textContent = `❌ ${data.error || 'Échec upload'}`;
            }
        } finally {
            btn.disabled = false;
        }
    };

    // =========================================================================
    // Keyboard Shortcuts (D = Deck A Play, L = Deck B Play, Space = Fullscreen)
    // =========================================================================
    document.addEventListener('keydown', (e) => {
        if (e.ctrlKey || e.metaKey || e.altKey) return;
        const t = e.target;
        const tag = t && t.tagName ? t.tagName.toUpperCase() : '';
        if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || (t && t.isContentEditable)) {
            return;
        }
        const key = (e.key || '').toLowerCase();
        if (e.code === 'Space' || key === ' ') {
            e.preventDefault();
            if (t && typeof t.blur === 'function' && tag === 'BUTTON') t.blur();
            toggleLibraryExpanded();
            return;
        }
        if (key === 'd') {
            e.preventDefault();
            togglePlay('a');
        } else if (key === 'l') {
            e.preventDefault();
            togglePlay('b');
        } else if (key === 'f') {
            e.preventDefault();
            toggleStudioFullscreen();
        } else if (e.key === 'Escape') {
            const shell = document.querySelector('.studio-shell');
            if (shell && shell.classList.contains('pseudo-fullscreen')) {
                toggleStudioFullscreen();
            }
        } else if (e.key === 'ArrowDown') {
            e.preventDefault();
            selectLibraryRow(1);
        } else if (e.key === 'ArrowUp') {
            e.preventDefault();
            selectLibraryRow(-1);
        }
    });

    function syncFullscreenButton() {
        const shell = document.querySelector('.studio-shell');
        const btn = document.getElementById('fullscreen-btn');
        const lbl = document.getElementById('fullscreen-label');
        const active = !!(document.fullscreenElement || document.webkitFullscreenElement || (shell && shell.classList.contains('pseudo-fullscreen')));
        if (btn) btn.classList.toggle('active', active);
        if (lbl) lbl.textContent = active ? 'Quitter' : 'Plein écran';
    }

    async function toggleStudioFullscreen() {
        const shell = document.querySelector('.studio-shell');
        const fsEl = document.fullscreenElement || document.webkitFullscreenElement;
        if (fsEl) {
            try {
                if (document.exitFullscreen) await document.exitFullscreen();
                else if (document.webkitExitFullscreen) document.webkitExitFullscreen();
            } catch (_) {}
            if (shell) shell.classList.remove('pseudo-fullscreen');
            syncFullscreenButton();
            return;
        }
        if (shell && shell.classList.contains('pseudo-fullscreen')) {
            shell.classList.remove('pseudo-fullscreen');
            syncFullscreenButton();
            return;
        }
        const target = document.documentElement;
        try {
            if (target.requestFullscreen) {
                await target.requestFullscreen();
            } else if (target.webkitRequestFullscreen) {
                target.webkitRequestFullscreen();
            } else if (shell) {
                shell.classList.add('pseudo-fullscreen');
            }
        } catch (_) {
            if (shell) shell.classList.toggle('pseudo-fullscreen');
        }
        syncFullscreenButton();
    }

    const fullscreenBtn = document.getElementById('fullscreen-btn');
    if (fullscreenBtn) {
        fullscreenBtn.onclick = () => toggleStudioFullscreen();
    }
    document.addEventListener('fullscreenchange', syncFullscreenButton);
    document.addEventListener('webkitfullscreenchange', syncFullscreenButton);

    const expandLibBtn = document.getElementById('expand-lib-btn');
    if (expandLibBtn) {
        expandLibBtn.onclick = () => toggleLibraryExpanded();
    }

    // =========================================================================
    // Hercules DJ Console MK2 USB HID Driver (WebHID + Linux /dev/hidraw SSE)
    // Exact byte/bitmask mapping from Mixxx Hercules-DJ-Console-Mk2-hid-scripts.js
    // =========================================================================
    const mk2State = {
        device: null,
        sse: null,
        backendMode: false,
        prev: null,
        jogSkipA: true,
        jogSkipB: true,
    };

    function mk2EncoderDelta(prevVal, curVal) {
        let rel = curVal - prevVal;
        if (rel > 100) rel -= 255;
        else if (rel < -100) rel += 255;
        return rel;
    }

    function mk2ByteToEqDb(b) {
        if (b <= 128) return -24.0 + (b / 128.0) * 24.0;
        return ((b - 128) / 127.0) * 6.0;
    }

    function setDeckEQFromHID(id, band, dbVal) {
        ensureAudioContext();
        const el = document.getElementById(`${id}-eq-${band.toLowerCase()}`);
        if (el) el.value = dbVal.toFixed(1);
        if (decks[id].nodes && ctx) {
            decks[id].nodes[`eq${band}`].gain.setTargetAtTime(dbVal, ctx.currentTime, 0.02);
        }
    }

    function setDeckGainFromHID(id, byteVal) {
        ensureAudioContext();
        const g = Math.max(0, Math.min(1.4, (byteVal / 255.0) * 1.25));
        const el = document.getElementById(`${id}-gain`);
        if (el) el.value = g.toFixed(2);
        if (decks[id].nodes && ctx) {
            decks[id].nodes.trimGain.gain.setTargetAtTime(g, ctx.currentTime, 0.02);
        }
    }

    function syncMk2Leds() {
        if (!mk2State.device && !mk2State.backendMode) return;
        let b1 = 0x04 | 0x08; // fx LEDs ON for Deck A/B
        let b2 = 0x00;
        const b3 = 0x00;
        if (isDeckPlaying(decks.a)) b2 |= 0x01;
        if (isDeckPlaying(decks.b)) b1 |= 0x40;
        if (document.getElementById('a-sync') && document.getElementById('a-sync').classList.contains('synced')) b2 |= 0x10;
        if (document.getElementById('b-sync') && document.getElementById('b-sync').classList.contains('synced')) b2 |= 0x20;

        if (mk2State.device && mk2State.device.opened) {
            mk2State.device.sendReport(0, new Uint8Array([b1, b2, b3])).catch(() => {});
        } else if (mk2State.backendMode) {
            fetch('/api/dj/hid/leds', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({ bytes: [b1, b2, b3] }),
            }).catch(() => {});
        }
    }

    function processHerculesMK2Packet(pkt) {
        // Expect pkt[0] === 0x01 (reportId) and pkt[1..20] payload matching Mixxx offsets
        if (!pkt || pkt.length < 19 || pkt[0] !== 0x01) return;
        const prev = mk2State.prev;
        if (!prev) {
            mk2State.prev = Uint8Array.from(pkt);
            mk2State.jogSkipA = true;
            mk2State.jogSkipB = true;
            return;
        }
        const pressed = (off, mask) => (pkt[off] & mask) !== 0 && (prev[off] & mask) === 0;
        const loadSelected = (deckId) => {
            const tr = libraryTracks[selectedLibraryIndex] || libraryTracks[0];
            if (!tr) return;
            if (autoSession.active) imposeAutoNextTrack(tr);
            else loadTrackToDeck(deckId, tr);
        };

        // Deck A buttons
        if (pressed(1, 0x80)) togglePlay('a');
        if (pressed(2, 0x01)) document.getElementById('a-cue').click();
        if (pressed(2, 0x02)) syncDeckBPM('a');
        if (pressed(2, 0x04)) selectLibraryRow(-1);
        if (pressed(2, 0x08)) selectLibraryRow(1);
        if (pressed(4, 0x04) || pressed(1, 0x10)) loadSelected('a');
        if (pressed(3, 0x08)) nudgeDeckPhase('a', -0.010);
        if (pressed(3, 0x04)) nudgeDeckPhase('a', 0.010);
        if (pressed(2, 0x40)) toggleEffect('a', 'jet_flanger');
        if (pressed(2, 0x20)) toggleEffect('a', 'echo_out');
        if (pressed(2, 0x10)) toggleEffect('a', 'filter_sweep');
        if (pressed(1, 0x40)) document.getElementById('a-loop').click();

        // Deck B buttons
        if (pressed(1, 0x02)) togglePlay('b');
        if (pressed(1, 0x04)) document.getElementById('b-cue').click();
        if (pressed(1, 0x08)) syncDeckBPM('b');
        if (pressed(4, 0x08) || pressed(1, 0x20)) loadSelected('b');
        if (pressed(3, 0x80)) nudgeDeckPhase('b', -0.010);
        if (pressed(3, 0x40)) nudgeDeckPhase('b', 0.010);
        if (pressed(2, 0x80)) toggleEffect('b', 'jet_flanger');
        if (pressed(3, 0x01)) toggleEffect('b', 'echo_out');
        if (pressed(3, 0x02)) toggleEffect('b', 'filter_sweep');
        if (pressed(1, 0x01)) document.getElementById('b-loop').click();

        // Analog pots & faders (update only when changed)
        if (pkt[12] !== prev[12] && !autoSession.active) {
            const xfVal = (pkt[12] / 255.0).toFixed(3);
            document.getElementById('crossfader').value = xfVal;
            ensureAudioContext();
            updateCrossfaderGain(xfVal);
        }
        if (pkt[9] !== prev[9]) setDeckEQFromHID('a', 'Low', mk2ByteToEqDb(pkt[9]));
        if (pkt[10] !== prev[10]) setDeckEQFromHID('a', 'Mid', mk2ByteToEqDb(pkt[10]));
        if (pkt[11] !== prev[11]) setDeckEQFromHID('a', 'High', mk2ByteToEqDb(pkt[11]));
        if (pkt[13] !== prev[13]) setDeckGainFromHID('a', pkt[13]);

        if (pkt[6] !== prev[6]) setDeckEQFromHID('b', 'Low', mk2ByteToEqDb(pkt[6]));
        if (pkt[7] !== prev[7]) setDeckEQFromHID('b', 'Mid', mk2ByteToEqDb(pkt[7]));
        if (pkt[8] !== prev[8]) setDeckEQFromHID('b', 'High', mk2ByteToEqDb(pkt[8]));
        if (pkt[14] !== prev[14]) setDeckGainFromHID('b', pkt[14]);

        // Pitch encoders (15 = A, 16 = B)
        if (pkt[15] !== prev[15]) {
            const r = mk2EncoderDelta(prev[15], pkt[15]);
            if (r !== 0) adjustDeckTempoUnit('a', r * 0.1);
        }
        if (pkt[16] !== prev[16]) {
            const r = mk2EncoderDelta(prev[16], pkt[16]);
            if (r !== 0) adjustDeckTempoUnit('b', r * 0.1);
        }

        // Jog wheels (17 = A, 18 = B)
        if (pkt[17] !== prev[17]) {
            if (mk2State.jogSkipA) mk2State.jogSkipA = false;
            else {
                const r = mk2EncoderDelta(prev[17], pkt[17]);
                if (r !== 0) nudgeDeckPhase('a', r * 0.008);
            }
        }
        if (pkt[18] !== prev[18]) {
            if (mk2State.jogSkipB) mk2State.jogSkipB = false;
            else {
                const r = mk2EncoderDelta(prev[18], pkt[18]);
                if (r !== 0) nudgeDeckPhase('b', r * 0.008);
            }
        }

        mk2State.prev = Uint8Array.from(pkt);
        syncMk2Leds();
    }

    function updateMk2ButtonUI(connected, infoText = '') {
        const btn = document.getElementById('mk2-hid-btn');
        const lbl = document.getElementById('mk2-hid-label');
        if (!btn || !lbl) return;
        btn.classList.toggle('active', connected);
        lbl.textContent = infoText || (connected ? '🎛 MK2 CONNECTÉE' : '🎛 MK2 HID');
    }

    async function connectHerculesMK2WebHID() {
        if (!navigator.hid) {
            alert('WebHID non supporté dans ce navigateur. Utilise Chromium/Chrome ou connecte via /dev/hidraw sous Linux.');
            return;
        }
        try {
            const devices = await navigator.hid.requestDevice({
                filters: [{ vendorId: 0x06f8, productId: 0xb100 }],
            });
            if (!devices || !devices.length) return;
            const dev = devices[0];
            if (!dev.opened) await dev.open();
            mk2State.device = dev;
            mk2State.backendMode = false;
            if (mk2State.sse) { mk2State.sse.close(); mk2State.sse = null; }
            mk2State.prev = null;

            dev.oninputreport = (ev) => {
                const arr = new Uint8Array(ev.data.byteLength + 1);
                arr[0] = ev.reportId || 1;
                arr.set(new Uint8Array(ev.data.buffer, ev.data.byteOffset, ev.data.byteLength), 1);
                processHerculesMK2Packet(arr);
            };
            updateMk2ButtonUI(true, '🎛 MK2 (WebHID)');
            syncMk2Leds();
        } catch (err) {
            alert(`Connexion Hercules MK2 HID échouée : ${err.message || err}`);
        }
    }

    async function initHerculesMK2HID() {
        // 1. Reconnect previously authorized WebHID device silently if available
        if (navigator.hid) {
            try {
                const existing = await navigator.hid.getDevices();
                const mk2 = existing.find(d => d.vendorId === 0x06f8 && d.productId === 0xb100);
                if (mk2) {
                    if (!mk2.opened) await mk2.open();
                    mk2State.device = mk2;
                    mk2.oninputreport = (ev) => {
                        const arr = new Uint8Array(ev.data.byteLength + 1);
                        arr[0] = ev.reportId || 1;
                        arr.set(new Uint8Array(ev.data.buffer, ev.data.byteOffset, ev.data.byteLength), 1);
                        processHerculesMK2Packet(arr);
                    };
                    updateMk2ButtonUI(true, '🎛 MK2 (WebHID)');
                    syncMk2Leds();
                    return;
                }
            } catch (_) {}
        }
        // 2. Fallback: attach Linux Go /dev/hidraw* SSE stream if device detected and readable
        try {
            const stRes = await fetch('/api/dj/hid/status');
            if (!stRes.ok) return;
            const st = await stRes.json();
            if (st.found && st.readable) {
                const sse = new EventSource('/api/dj/hid/events');
                mk2State.sse = sse;
                mk2State.backendMode = true;
                sse.onmessage = (ev) => {
                    try {
                        const msg = JSON.parse(ev.data);
                        if (msg && Array.isArray(msg.bytes)) {
                            const pkt = new Uint8Array(msg.bytes.length + 1);
                            pkt[0] = msg.report_id || 1;
                            for (let i = 0; i < msg.bytes.length; i++) pkt[i + 1] = msg.bytes[i];
                            processHerculesMK2Packet(pkt);
                        }
                    } catch (_) {}
                };
                sse.onerror = () => {
                    updateMk2ButtonUI(false);
                };
                updateMk2ButtonUI(true, '🎛 MK2 (USB)');
                syncMk2Leds();
            } else if (st.found && !st.readable) {
                updateMk2ButtonUI(false, '🎛 MK2 détectée (cliquer)');
            }
        } catch (_) {}
    }

    const mk2HidBtn = document.getElementById('mk2-hid-btn');
    if (mk2HidBtn) {
        mk2HidBtn.onclick = connectHerculesMK2WebHID;
    }

    // =========================================================================
    // Pioneer DDJ-FLX4 USB MIDI Driver & Mapping (ALSA RawMIDI SSE + WebMIDI)
    // Complete mapping ported from Mixxx Pioneer-DDJ-FLX4.midi.xml / script.js
    // + Pioneer Smart Fader, Smart CFX, Pad FX1 & Pre-Fader VU Meters
    // =========================================================================
    const FLX4_KEEPALIVE_SYSEX = [0xF0, 0x00, 0x40, 0x05, 0x00, 0x00, 0x04, 0x05, 0x00, 0x50, 0x02, 0xF7];
    const FLX4_TEMPO_RANGES = [0.06, 0.10, 0.16, 0.25];
    const FLX4_BEATLOOP_SIZES = [0.25, 0.5, 1, 2, 4, 8, 16, 32];
    const FLX4_BEATJUMP_BASE = [-1, 1, -2, 2, -4, 4, -8, 8];
    const FLX4_FX_LIST = ['echo_out', 'jet_flanger', 'filter_sweep', 'vinyl_brake'];
    const FLX4_BEAT_DIVS = [0.25, 0.5, 0.75, 1.0, 2.0, 4.0];

    const flx4State = {
        connected: false,
        transport: '', // 'backend' | 'webmidi'
        sse: null,
        midiAccess: null,
        midiIn: null,
        midiOut: null,
        keepAliveTimer: null,
        hotplugTimer: null,
        outQueue: [],
        flushTimer: null,
        ledCache: {},
        msb: {},
        hasLSB: {},
        msbTimers: {},
        shift: { a: false, b: false },
        padMode: { a: 'hotcue', b: 'hotcue' },
        jogTouched: { a: false, b: false },
        jogWasPlaying: { a: false, b: false },
        jogScrubTimer: { a: null, b: null },
        pitchBendTimer: { a: null, b: null },
        pitchBendBaseRate: { a: null, b: null },
        lastTempoNorm: { a: 0, b: 0 },
        tempoSyncAnchor: { a: null, b: null },
        cuePreviewing: { a: false, b: false },
        loopAdjustIn: { a: false, b: false },
        loopAdjustOut: { a: false, b: false },
        padRollActive: { a: false, b: false },
        beatjumpMult: { a: 1, b: 1 },
        smartCfx: false,
        smartFader: false,
        smartFaderSyncedTarget: '',
        beatFxIdx: 0,
        beatFxDivIdx: 1, // 0.5 beat default
        beatFxDepth: 0.65,
        beatFxCh1: true,
        beatFxCh2: false,
        lastVuMs: 0,
        vuBuf: new Uint8Array(128),
        lastVuSent: { a: -1, b: -1 },
    };

    function updateFLX4ButtonUI(connected, labelText = '') {
        const btn = document.getElementById('flx4-midi-btn');
        const lbl = document.getElementById('flx4-midi-label');
        if (!btn || !lbl) return;
        btn.classList.toggle('active', !!connected);
        lbl.textContent = labelText || (connected ? '🎛 FLX4 CONNECTÉE' : '🎛 FLX4 MIDI');
    }

    function armFLX4TempoSoftTakeover(id) {
        if (id !== 'a' && id !== 'b') return;
        flx4State.tempoSyncAnchor[id] = {
            sliderNorm: flx4State.lastTempoNorm[id] || 0,
            baseRatio: getDeckRate(decks[id]),
            engaged: false,
        };
    }

    function clearFLX4TempoSyncAnchor(id) {
        if (id === 'a' || id === 'b') {
            flx4State.tempoSyncAnchor[id] = null;
        }
    }

    function queueFLX4Raw(bytes, forceSend = false) {
        if (!flx4State.connected || !bytes || !bytes.length) return;
        if (bytes.length === 3 && bytes[0] !== 0xF0) {
            const key = `${bytes[0]}_${bytes[1]}`;
            if (!forceSend && flx4State.ledCache[key] === bytes[2]) return;
            flx4State.ledCache[key] = bytes[2];
        }
        if (flx4State.transport === 'webmidi' && flx4State.midiOut) {
            try { flx4State.midiOut.send(bytes); } catch (_) {}
            return;
        }
        if (flx4State.transport === 'backend') {
            for (let i = 0; i < bytes.length; i++) flx4State.outQueue.push(bytes[i] & 0xFF);
            if (!flx4State.flushTimer) {
                flx4State.flushTimer = setTimeout(flushFLX4OutQueue, 16);
            }
        }
    }

    function flushFLX4OutQueue() {
        flx4State.flushTimer = null;
        if (!flx4State.outQueue.length || flx4State.transport !== 'backend') {
            flx4State.outQueue.length = 0;
            return;
        }
        const batch = flx4State.outQueue.splice(0, 512);
        fetch('/api/dj/midi/flx4/send', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ bytes: batch }),
        }).catch(() => {});
        if (flx4State.outQueue.length > 0 && !flx4State.flushTimer) {
            flx4State.flushTimer = setTimeout(flushFLX4OutQueue, 16);
        }
    }

    function sendFLX4Short(status, data1, data2, force = false) {
        queueFLX4Raw([status & 0xFF, data1 & 0x7F, data2 & 0x7F], force);
    }

    function notifyFLX4TrackLoaded(id) {
        if (!flx4State.connected) return;
        const ch = id === 'a' ? 0 : 1;
        sendFLX4Short(0x9F, ch, decks[id] && decks[id].track ? 0x7F : 0x00, true);
        syncFLX4Leds();
    }

    function syncFLX4Leds(force = false) {
        if (!flx4State.connected) return;
        const padModeNotes = {
            hotcue: 0x1B,
            keyboard: 0x69,
            padfx1: 0x1E,
            padfx2: 0x6B,
            beatjump: 0x20,
            beatloop: 0x6D,
            sampler: 0x22,
            keyshift: 0x6F,
        };

        for (const id of ['a', 'b']) {
            const d = decks[id];
            const st = id === 'a' ? 0x90 : 0x91;
            const padSt = id === 'a' ? 0x97 : 0x99;
            const padShiftSt = id === 'a' ? 0x98 : 0x9A;
            const playing = isDeckPlaying(d);
            const hasTrack = !!(d && d.track);
            const synced = !!(document.getElementById(`${id}-sync`) && document.getElementById(`${id}-sync`).classList.contains('synced'));

            // Play/Pause & Cue LEDs (normal + shift layer)
            sendFLX4Short(st, 0x0B, playing ? 0x7F : 0x00, force);
            sendFLX4Short(st, 0x47, playing ? 0x7F : 0x00, force);
            sendFLX4Short(st, 0x0C, (!playing && hasTrack) ? 0x7F : 0x00, force);
            sendFLX4Short(st, 0x48, (!playing && hasTrack) ? 0x7F : 0x00, force);

            // Beat Sync & Channel Headphone Cue (PFL)
            sendFLX4Short(st, 0x58, synced ? 0x7F : 0x00, force);
            sendFLX4Short(st, 0x54, d.pflActive ? 0x7F : 0x00, force);

            // Loop buttons
            sendFLX4Short(st, 0x10, hasTrack ? 0x7F : 0x00, force);
            sendFLX4Short(st, 0x11, (hasTrack && (d.loopInPending || d.loopActive)) ? 0x7F : (hasTrack ? 0x7F : 0x00), force);
            sendFLX4Short(st, 0x4D, d.loopActive ? 0x7F : 0x00, force);
            sendFLX4Short(st, 0x50, d.loopActive ? 0x7F : 0x00, force);

            // Pad Mode button LED
            const curMode = flx4State.padMode[id] || 'hotcue';
            for (const [mName, note] of Object.entries(padModeNotes)) {
                sendFLX4Short(st, note, curMode === mName ? 0x7F : 0x00, force);
            }

            // Hot Cue 1..8 Pad LEDs
            for (let p = 0; p < 8; p++) {
                const hcOn = typeof d.hotcues[p] === 'number' ? 0x7F : 0x00;
                sendFLX4Short(padSt, 0x00 + p, hcOn, force);
                sendFLX4Short(padShiftSt, 0x00 + p, hcOn, force);
            }

            // Beat Loop 1..8 Pad LEDs
            for (let p = 0; p < 8; p++) {
                const sz = FLX4_BEATLOOP_SIZES[p];
                const blOn = (d.loopActive && d.beatLoopSize === sz) ? 0x7F : 0x00;
                sendFLX4Short(padSt, 0x60 + p, blOn, force);
                sendFLX4Short(padShiftSt, 0x60 + p, blOn, force);
            }

            // Pad FX1 1..8 Pad LEDs
            for (let p = 0; p < 4; p++) {
                const fxOn = d.fxActive[FLX4_FX_LIST[p]] ? 0x7F : 0x00;
                sendFLX4Short(padSt, 0x10 + p, fxOn, force);
            }

            // Beat Jump & Sampler ready LEDs
            for (let p = 0; p < 8; p++) {
                sendFLX4Short(padSt, 0x20 + p, hasTrack ? 0x7F : 0x00, force);
                sendFLX4Short(padSt, 0x30 + p, p < 4 ? (d.fxActive[FLX4_FX_LIST[p]] ? 0x7F : 0x00) : (hasTrack ? 0x7F : 0x00), force);
            }
        }

        // Beat FX LED
        const fxName = FLX4_FX_LIST[flx4State.beatFxIdx] || 'echo_out';
        const beatFxOn = (flx4State.beatFxCh1 && decks.a.fxActive[fxName])
            || (flx4State.beatFxCh2 && decks.b.fxActive[fxName])
            || (!flx4State.beatFxCh1 && !flx4State.beatFxCh2 && (decks.a.fxActive[fxName] || decks.b.fxActive[fxName]));
        sendFLX4Short(0x94, 0x47, beatFxOn ? 0x7F : 0x00, force);
        sendFLX4Short(0x94, 0x43, beatFxOn ? 0x7F : 0x00, force);

        // Smart CFX & Smart Fader LEDs
        sendFLX4Short(0x96, 0x00, flx4State.smartCfx ? 0x7F : 0x00, force);
        sendFLX4Short(0x96, 0x08, flx4State.smartFader ? 0x7F : 0x00, force);
    }

    function updateFLX4VuMeters() {
        if (!flx4State.connected || !ctx) return;
        const nowMs = performance.now();
        if (nowMs - flx4State.lastVuMs < 55) return;
        flx4State.lastVuMs = nowMs;

        for (const id of ['a', 'b']) {
            const d = decks[id];
            const status = id === 'a' ? 0xB0 : 0xB1;
            let level7 = 0;
            if (d.nodes && d.nodes.deckAnalyser && isDeckPlaying(d)) {
                d.nodes.deckAnalyser.getByteTimeDomainData(flx4State.vuBuf);
                let peak = 0;
                for (let i = 0; i < flx4State.vuBuf.length; i++) {
                    const v = Math.abs(flx4State.vuBuf[i] - 128) / 128.0;
                    if (v > peak) peak = v;
                }
                level7 = Math.max(0, Math.min(127, Math.round(Math.pow(Math.min(1.0, peak * 1.35), 0.72) * 118)));
            }
            if (flx4State.lastVuSent[id] !== level7) {
                flx4State.lastVuSent[id] = level7;
                sendFLX4Short(status, 0x02, level7, true);
            }
        }
    }

    function setFLX4DeckLoopRange(id, startSec, endSec, beatSize = null) {
        const d = decks[id];
        if (!d || !d.track || autoSession.active) return;
        const dur = getDeckDuration(d);
        const s = Math.max(0, startSec);
        const e = dur > 0 ? Math.min(dur - 0.02, endSec) : endSec;
        if (!(e > s + 0.04)) return;
        d.loopStart = s;
        d.loopEnd = e;
        d.loopActive = true;
        d.loopInPending = false;
        d.beatLoopSize = beatSize;
        if (d.manualPlay && d.manualPlay.source && d.audioBuffer && e <= d.audioBuffer.duration) {
            d.manualPlay.source.loopStart = s;
            d.manualPlay.source.loopEnd = e;
            d.manualPlay.source.loop = true;
        }
        const loopBtn = document.getElementById(`${id}-loop`);
        if (loopBtn) loopBtn.classList.add('active');
        drawWaveform(d);
        syncFLX4Leds();
    }

    function clearFLX4DeckLoop(id) {
        const d = decks[id];
        if (!d) return;
        d.loopActive = false;
        d.loopInPending = false;
        d.beatLoopSize = null;
        flx4State.loopAdjustIn[id] = false;
        flx4State.loopAdjustOut[id] = false;
        if (d.manualPlay && d.manualPlay.source && ctx) {
            d.manualPlay.anchorOffsetSec = getDeckPosition(d);
            d.manualPlay.anchorCtxTime = ctx.currentTime;
            d.manualPlay.source.loop = false;
        }
        const loopBtn = document.getElementById(`${id}-loop`);
        if (loopBtn) loopBtn.classList.remove('active');
        drawWaveform(d);
        syncFLX4Leds();
    }

    function toggleFLX4BeatLoop(id, beats) {
        const d = decks[id];
        if (!d || !d.track || autoSession.active) return;
        if (d.loopActive && d.beatLoopSize === beats) {
            clearFLX4DeckLoop(id);
            return;
        }
        const effBpm = Math.max(60, (getEffectiveBaseBPM(d) || d.track.bpm || 120) * getDeckRate(d));
        const curPos = getDeckPosition(d);
        const start = d.audioBuffer ? findBeatFromGrid(d, curPos, false, 0) : curPos;
        const lenSec = beats * (60.0 / effBpm);
        setFLX4DeckLoopRange(id, start, start + lenSec, beats);
    }

    function scaleFLX4ActiveLoop(id, factor) {
        const d = decks[id];
        if (!d || !d.track || autoSession.active) return;
        if (!d.loopActive) {
            // When no loop is active, jump cleanly between Mix-In and Mix-Out markers
            const dur = getDeckDuration(d);
            const target = factor < 1 ? getEffectiveIntroSec(d, dur) : getEffectiveOutroSec(d, dur);
            if (target >= 0) seekManualDeck(id, target);
            return;
        }
        const curLen = d.loopEnd - d.loopStart;
        const nextLen = curLen * factor;
        if (nextLen < 0.05 || nextLen > 64) return;
        const nextBeatSize = d.beatLoopSize ? d.beatLoopSize * factor : null;
        setFLX4DeckLoopRange(id, d.loopStart, d.loopStart + nextLen, nextBeatSize);
    }

    function beatjumpFLX4Deck(id, beats) {
        const d = decks[id];
        if (!d || !d.track || autoSession.active) return;
        const baseBpm = Math.max(60, getEffectiveBaseBPM(d) || d.track.bpm || 120);
        const deltaSec = beats * (60.0 / baseBpm);
        if (d.loopActive) {
            const dur = getDeckDuration(d);
            const len = d.loopEnd - d.loopStart;
            const ns = Math.max(0, Math.min((dur > 0 ? dur - len - 0.05 : d.loopStart + deltaSec), d.loopStart + deltaSec));
            setFLX4DeckLoopRange(id, ns, ns + len, d.beatLoopSize);
        }
        nudgeDeckPhase(id, deltaSec);
    }

    function applyFLX4PitchBend(id, relTicks) {
        const d = decks[id];
        if (!d || !d.track || autoSession.active || !isDeckPlaying(d)) return;
        ensureAudioContext();
        if (flx4State.pitchBendBaseRate[id] === null) {
            flx4State.pitchBendBaseRate[id] = getDeckRate(d);
        }
        const baseRate = flx4State.pitchBendBaseRate[id];
        const bend = Math.max(-0.12, Math.min(0.12, relTicks * 0.0045));
        const bentRate = Math.max(0.5, Math.min(1.6, baseRate * (1.0 + bend)));

        if (d.manualPlay && ctx) {
            const now = ctx.currentTime;
            const mp = d.manualPlay;
            if (now >= mp.anchorCtxTime) {
                mp.anchorOffsetSec = getDeckPosition(d);
                mp.anchorCtxTime = now;
            }
            mp.playbackRate = bentRate;
            try { mp.source.playbackRate.setValueAtTime(bentRate, now); } catch (_) {}
        } else if (d.audio && !d.audio.paused) {
            d.audio.playbackRate = bentRate;
        }

        if (flx4State.pitchBendTimer[id]) clearTimeout(flx4State.pitchBendTimer[id]);
        flx4State.pitchBendTimer[id] = setTimeout(() => {
            flx4State.pitchBendTimer[id] = null;
            const restore = flx4State.pitchBendBaseRate[id];
            flx4State.pitchBendBaseRate[id] = null;
            if (restore !== null) {
                setDeckPlaybackRate(id, restore);
            }
        }, 110);
    }

    function handleFLX4JogTurn(id, relTicks, mode = 'platter') {
        if (!relTicks || autoSession.active) return;
        const d = decks[id];
        if (!d || !d.track) return;

        // Loop In / Out fine adjust with Jog
        if (d.loopActive && (flx4State.loopAdjustIn[id] || flx4State.loopAdjustOut[id])) {
            const step = relTicks * 0.012;
            if (flx4State.loopAdjustIn[id]) {
                setFLX4DeckLoopRange(id, Math.min(d.loopEnd - 0.08, d.loopStart + step), d.loopEnd, null);
            } else {
                setFLX4DeckLoopRange(id, d.loopStart, Math.max(d.loopStart + 0.08, d.loopEnd + step), null);
            }
            return;
        }

        // Shift + Jog = Fast track search
        if (mode === 'search' || flx4State.shift[id]) {
            nudgeDeckPhase(id, relTicks * 0.36);
            return;
        }

        // Platter top touched or deck paused -> direct playhead scrub
        if (flx4State.jogTouched[id] || !isDeckPlaying(d)) {
            const dur = getDeckDuration(d);
            const cur = getDeckPosition(d);
            const nextPos = Math.max(0, Math.min(dur > 0 ? dur - 0.05 : cur + relTicks * 0.018, cur + relTicks * 0.018));
            d.manualOffset = nextPos;
            if (!d.audioBuffer && d.audio) {
                d.audio.currentTime = nextPos;
            }
            drawWaveform(d);
            drawDualScrollingWaveform();
            return;
        }

        // Playing & untouched / side nudge -> smooth temporary Pitch Bend
        applyFLX4PitchBend(id, relTicks);
    }

    function handleFLX4CueButton(id, pressed) {
        const d = decks[id];
        if (!d || !d.track || autoSession.active) return;
        ensureAudioContext();

        if (pressed) {
            if (isDeckPlaying(d) && !flx4State.cuePreviewing[id]) {
                // Playing -> Stop and return to Cue point
                stopManualAudioSource(id, false);
                const cueTarget = typeof d.cuePointSec === 'number' ? d.cuePointSec : (d.track.intro_trim > 0 ? d.track.intro_trim : 0);
                seekManualDeck(id, cueTarget);
                drawWaveform(d);
                drawDualScrollingWaveform();
                syncFLX4Leds();
                return;
            }

            const curPos = getDeckPosition(d);
            const curCue = typeof d.cuePointSec === 'number' ? d.cuePointSec : (d.track.intro_trim > 0 ? d.track.intro_trim : 0);
            if (Math.abs(curPos - curCue) > 0.08) {
                // Paused away from Cue -> Set new beat-snapped Cue point here
                const snapped = d.audioBuffer ? findBeatFromGrid(d, curPos, false, 0) : curPos;
                d.cuePointSec = snapped;
                d.manualOffset = snapped;
                d.track.intro_trim = snapped;
                saveTrackCue(d.track, { intro_trim: snapped });
                drawWaveform(d);
                drawDualScrollingWaveform();
                syncFLX4Leds();
                return;
            }

            // Paused at Cue point -> Hold for momentary Cue Preview
            flx4State.cuePreviewing[id] = true;
            if (d.audioBuffer && ctx) {
                startManualAudioSource(id, curCue, ctx.currentTime + 0.012);
            } else if (d.audio) {
                d.audio.currentTime = curCue;
                d.audio.playbackRate = getDeckRate(d);
                d.audio.play().catch(() => {});
                d.playing = true;
                setPlayBtnState(id, '⏸ CUE', true);
            }
        } else if (flx4State.cuePreviewing[id]) {
            // Released without Play latch -> stop & snap back to Cue
            flx4State.cuePreviewing[id] = false;
            const cueTarget = typeof d.cuePointSec === 'number' ? d.cuePointSec : 0;
            stopManualAudioSource(id, false);
            seekManualDeck(id, cueTarget);
            drawWaveform(d);
            drawDualScrollingWaveform();
            syncFLX4Leds();
        }
    }

    function receiveFLX414Bit(key, isMSB, val7, defaultMSB, onValue) {
        const v = val7 & 0x7F;
        if (isMSB) {
            flx4State.msb[key] = v;
            if (!flx4State.hasLSB[key]) {
                if (flx4State.msbTimers[key]) clearTimeout(flx4State.msbTimers[key]);
                flx4State.msbTimers[key] = setTimeout(() => {
                    flx4State.msbTimers[key] = null;
                    if (!flx4State.hasLSB[key]) {
                        onValue(v << 7);
                    }
                }, 8);
            }
            return;
        }
        flx4State.hasLSB[key] = true;
        if (flx4State.msbTimers[key]) {
            clearTimeout(flx4State.msbTimers[key]);
            flx4State.msbTimers[key] = null;
        }
        const msb = (flx4State.msb[key] !== undefined) ? flx4State.msb[key] : defaultMSB;
        onValue(((msb & 0x7F) << 7) | v);
    }

    function applyFLX4Eq14(id, band, full14) {
        ensureAudioContext();
        let db = 0;
        if (Math.abs(full14 - 8192) > 280) {
            db = full14 < 8192
                ? -24.0 + (full14 / 8192.0) * 24.0
                : ((full14 - 8192) / 8191.0) * 6.0;
        }
        const el = document.getElementById(`${id}-eq-${band.toLowerCase()}`);
        if (el) el.value = db.toFixed(1);
        if (decks[id].nodes && ctx) {
            decks[id].nodes[`eq${band}`].gain.setTargetAtTime(db, ctx.currentTime, 0.018);
        }
    }

    function applyFLX4Trim14(id, full14) {
        ensureAudioContext();
        let g = 1.0;
        if (Math.abs(full14 - 8192) > 240) {
            g = full14 < 8192
                ? (full14 / 8192.0) * 1.0
                : 1.0 + ((full14 - 8192) / 8191.0) * 0.40;
        }
        const el = document.getElementById(`${id}-gain`);
        if (el) el.value = g.toFixed(2);
        if (decks[id].nodes && ctx) {
            decks[id].nodes.trimGain.gain.setTargetAtTime(g, ctx.currentTime, 0.018);
        }
    }

    function applyFLX4Tempo14(id, full14) {
        const d = decks[id];
        if (!d) return;
        let norm = (full14 - 8192) / 8192.0; // -1.0 (top -) .. +1.0 (bottom +)
        if (Math.abs(norm) < 0.006) norm = 0;
        flx4State.lastTempoNorm[id] = norm;

        if (autoSession.active) {
            d.syncLockMsg = '🔒 AUTO-DJ ACTIF — Passe en MANUEL pour régler le Tempo';
            d.syncLockUntil = performance.now() + 1800;
            return;
        }

        const range = d.tempoRange || 0.16;
        const directRatio = 1.0 + norm * range;
        let targetRatio = directRatio;

        // Smooth Relative Pickup after SYNC BPM: responds on the very first millimeter without pitch jump!
        const anchor = flx4State.tempoSyncAnchor[id];
        if (anchor) {
            const deltaNorm = norm - anchor.sliderNorm;
            if (!anchor.engaged) {
                if (Math.abs(deltaNorm) < 0.004) {
                    return; // ignore tiny ADC noise while untouched so SYNC stays locked
                }
                anchor.engaged = true;
            }
            const minRatio = 1.0 - range;
            const maxRatio = 1.0 + range;
            if (deltaNorm >= 0) {
                const span = Math.max(0.06, 1.0 - anchor.sliderNorm);
                const u = Math.min(1.0, deltaNorm / span);
                targetRatio = anchor.baseRatio + u * (maxRatio - anchor.baseRatio);
            } else {
                const span = Math.max(0.06, anchor.sliderNorm + 1.0);
                const u = Math.min(1.0, Math.abs(deltaNorm) / span);
                targetRatio = anchor.baseRatio - u * (anchor.baseRatio - minRatio);
            }
            // Once slider reaches full travel or converges onto 1:1 absolute curve, release anchor cleanly
            if (Math.abs(norm) >= 0.98 || Math.abs(targetRatio - directRatio) <= 0.003) {
                flx4State.tempoSyncAnchor[id] = null;
            }
        }

        // Manual tempo movement disengages SYNC indicator cleanly
        const syncBtn = document.getElementById(`${id}-sync`);
        if (syncBtn && syncBtn.classList.contains('synced')) {
            syncBtn.classList.remove('synced');
            syncFLX4Leds();
        }

        if (flx4State.pitchBendBaseRate[id] !== null) {
            flx4State.pitchBendBaseRate[id] = targetRatio;
        }
        setDeckPlaybackRate(id, targetRatio);
        if (d.fxActive.echo_out || d.fxActive.jet_flanger) {
            applyFLX4BeatFxParams();
        }
    }

    function applyFLX4Crossfader14(full14) {
        if (autoSession.active) return;
        ensureAudioContext();
        const xf = Math.max(0, Math.min(1, full14 / 16383.0));
        const xfEl = document.getElementById('crossfader');
        if (xfEl) xfEl.value = xf.toFixed(3);
        updateCrossfaderGain(xf);

        // Pioneer Smart Fader: automatic BPM sync + smooth Bass-Swap across crossfader travel
        if (flx4State.smartFader && decks.a.track && decks.b.track && ctx) {
            const incoming = activeMasterDeck === 'a' ? 'b' : 'a';
            if (xf > 0.04 && xf < 0.96 && flx4State.smartFaderSyncedTarget !== incoming) {
                flx4State.smartFaderSyncedTarget = incoming;
                syncDeckBPM(incoming);
            } else if (xf <= 0.02) {
                activeMasterDeck = 'a';
                flx4State.smartFaderSyncedTarget = '';
                updateMasterIndicator();
            } else if (xf >= 0.98) {
                activeMasterDeck = 'b';
                flx4State.smartFaderSyncedTarget = '';
                updateMasterIndicator();
            }

            if (decks.a.nodes && decks.b.nodes) {
                // Smooth bass swap centered at 50%: incoming bass rises to 0dB by 55%, outgoing bass cuts past 45%
                const lowA = xf <= 0.45 ? 0.0 : -18.0 * ((xf - 0.45) / 0.55);
                const lowB = xf >= 0.55 ? 0.0 : -18.0 * ((0.55 - xf) / 0.55);
                decks.a.nodes.eqLow.gain.setTargetAtTime(lowA, ctx.currentTime, 0.025);
                decks.b.nodes.eqLow.gain.setTargetAtTime(lowB, ctx.currentTime, 0.025);
                document.getElementById('a-eq-low').value = lowA.toFixed(1);
                document.getElementById('b-eq-low').value = lowB.toFixed(1);
            }
        }
    }

    function applyFLX4BeatFxParams() {
        ensureAudioContext();
        if (!ctx) return;
        const now = ctx.currentTime;
        const divBeats = FLX4_BEAT_DIVS[flx4State.beatFxDivIdx] || 0.5;
        const depth = flx4State.beatFxDepth;
        for (const id of ['a', 'b']) {
            const d = decks[id];
            if (!d.nodes) continue;
            const bpm = Math.max(70, (getEffectiveBaseBPM(d) || (d.track && d.track.bpm) || 120) * getDeckRate(d));
            const beatSec = 60.0 / bpm;
            if (d.fxActive.echo_out) {
                d.nodes.echoDelay.delayTime.setTargetAtTime(Math.min(1.9, beatSec * divBeats), now, 0.02);
                d.nodes.echoWet.gain.setTargetAtTime(0.25 + 0.70 * depth, now, 0.025);
                d.nodes.echoFb.gain.setTargetAtTime(0.35 + 0.42 * depth, now, 0.025);
            }
            if (d.fxActive.jet_flanger) {
                d.nodes.flLfo.frequency.setTargetAtTime(1.0 / Math.max(0.25, 4.0 * divBeats * beatSec), now, 0.02);
                d.nodes.flWet.gain.setTargetAtTime(0.20 + 0.55 * depth, now, 0.025);
                d.nodes.flFb.gain.setTargetAtTime(0.35 + 0.45 * depth, now, 0.025);
            }
        }
    }

    function getFLX4BeatFxTargetDecks() {
        if (flx4State.beatFxCh1 && !flx4State.beatFxCh2) return ['a'];
        if (flx4State.beatFxCh2 && !flx4State.beatFxCh1) return ['b'];
        return ['a', 'b'];
    }

    function processFLX4MIDIMessage(msg) {
        if (!msg || msg.length < 2) return;
        let status = msg[0] & 0xFF;
        if (status === 0xF0 || status >= 0xF8) return; // ignore SysEx & Real-Time clock
        const d1 = msg[1] & 0x7F;
        let d2 = (msg.length > 2 ? msg[2] : 0) & 0x7F;

        // Normalize Note-Off (0x80..0x8F) into Note-On velocity 0 (0x90..0x9F)
        if ((status & 0xF0) === 0x80) {
            status = 0x90 | (status & 0x0F);
            d2 = 0;
        }

        const loadSelectedTo = (deckId) => {
            const tr = libraryTracks[selectedLibraryIndex] || libraryTracks[0];
            if (!tr) return;
            if (autoSession.active) imposeAutoNextTrack(tr);
            else loadTrackToDeck(deckId, tr);
        };

        // ---------------------------------------------------------------------
        // 1. BROWSE, LOAD, MASTER MIXER, CFX & SMART CONTROLS (0x96 / 0xB6)
        // ---------------------------------------------------------------------
        if (status === 0xB6) {
            if (d1 === 0x40) {
                // BROWSE rotary encoder (7-bit two's complement)
                const rel = d2 < 64 ? d2 : d2 - 128;
                if (rel !== 0) selectLibraryRow(rel);
                return;
            }
            if (d1 === 0x64) {
                // SHIFT + BROWSE rotate -> Waveform Zoom
                const zoomIn = d2 < 64;
                for (const id of ['a', 'b']) {
                    const d = decks[id];
                    if (!d.track) continue;
                    const curIdx = WAVE_ZOOM_STEPS.indexOf(d.waveZoom);
                    const nextIdx = zoomIn
                        ? Math.min(WAVE_ZOOM_STEPS.length - 1, Math.max(0, curIdx) + 1)
                        : Math.max(0, curIdx - 1);
                    setDeckWaveZoom(d, WAVE_ZOOM_STEPS[nextIdx], getDeckPosition(d));
                }
                return;
            }
            if (d1 === 0x1F || d1 === 0x3F) {
                receiveFLX414Bit('xf', d1 === 0x1F, d2, 0x40, (full) => applyFLX4Crossfader14(full));
                return;
            }
            if (d1 === 0x17 || d1 === 0x37) {
                receiveFLX414Bit('cfx_a', d1 === 0x17, d2, 0x40, (full) => setDeckCFX('a', (full - 8192) / 8192.0, flx4State.smartCfx));
                return;
            }
            if (d1 === 0x18 || d1 === 0x38) {
                receiveFLX414Bit('cfx_b', d1 === 0x18, d2, 0x40, (full) => setDeckCFX('b', (full - 8192) / 8192.0, flx4State.smartCfx));
                return;
            }
            if (d1 === 0x0C || d1 === 0x2C) {
                // HEADPHONES MIXING (CUE <-> MASTER)
                receiveFLX414Bit('head_mix', d1 === 0x0C, d2, 0x00, (full) => {
                    cueState.mix = Math.max(0, Math.min(1, full / 16383.0));
                    const mixEl = document.getElementById('cue-mix');
                    if (mixEl) mixEl.value = cueState.mix.toFixed(2);
                    const lbl = document.getElementById('cue-mix-val');
                    if (lbl) {
                        const mPct = Math.round(cueState.mix * 100);
                        lbl.textContent = mPct <= 2 ? '100% PFL' : (mPct >= 98 ? '100% MASTER' : `${100 - mPct}/${mPct}`);
                    }
                    ensureAudioContext();
                    updateCueDeckGains();
                });
                return;
            }
            return;
        }

        if (status === 0x96) {
            if (d2 === 0) return;
            if (d1 === 0x41) {
                toggleLibraryExpanded();
            } else if (d1 === 0x42) {
                const tr = libraryTracks[selectedLibraryIndex];
                if (tr) toggleLibraryPrelisten(tr);
            } else if (d1 === 0x46) {
                if (libraryExpanded) toggleLibraryExpanded(false);
                loadSelectedTo('a');
            } else if (d1 === 0x47) {
                if (libraryExpanded) toggleLibraryExpanded(false);
                loadSelectedTo('b');
            } else if (d1 === 0x00) {
                flx4State.smartCfx = !flx4State.smartCfx;
                setDeckCFX('a', decks.a.cfxValue, flx4State.smartCfx);
                setDeckCFX('b', decks.b.cfxValue, flx4State.smartCfx);
                syncFLX4Leds();
            } else if (d1 === 0x08 || d1 === 0x09) {
                if (flx4State.shift.a || flx4State.shift.b || d1 === 0x09) {
                    if (autoSession.active) triggerPixelAutoMixNow();
                    else triggerMixNow();
                } else {
                    flx4State.smartFader = !flx4State.smartFader;
                    flx4State.smartFaderSyncedTarget = '';
                    if (!flx4State.smartFader && ctx) {
                        for (const id of ['a', 'b']) {
                            if (decks[id].nodes) decks[id].nodes.eqLow.gain.setTargetAtTime(0, ctx.currentTime, 0.04);
                            document.getElementById(`${id}-eq-low`).value = '0';
                        }
                    }
                    syncFLX4Leds();
                }
            }
            return;
        }

        // ---------------------------------------------------------------------
        // 2. BEAT FX SECTION (0x94 / 0x95 / 0xB4)
        // ---------------------------------------------------------------------
        if (status === 0xB4 && (d1 === 0x02 || d1 === 0x22)) {
            receiveFLX414Bit('beatfx_depth', d1 === 0x02, d2, 0x40, (full) => {
                flx4State.beatFxDepth = Math.max(0, Math.min(1, full / 16383.0));
                applyFLX4BeatFxParams();
            });
            return;
        }
        if (status === 0x94 || status === 0x95) {
            if (status === 0x94 && d1 === 0x10) {
                flx4State.beatFxCh1 = d2 > 0;
                syncFLX4Leds();
                return;
            }
            if (status === 0x95 && d1 === 0x11) {
                flx4State.beatFxCh2 = d2 > 0;
                syncFLX4Leds();
                return;
            }
            if (d2 === 0) return;
            if (d1 === 0x63) {
                flx4State.beatFxIdx = (flx4State.beatFxIdx + 1) % FLX4_FX_LIST.length;
                const fxLabel = FLX4_FX_LIST[flx4State.beatFxIdx].replace('_', ' ').toUpperCase();
                for (const id of getFLX4BeatFxTargetDecks()) {
                    decks[id].syncLockMsg = `🎛 BEAT FX : ${fxLabel}`;
                    decks[id].syncLockUntil = performance.now() + 1800;
                }
                syncFLX4Leds();
            } else if (d1 === 0x64) {
                flx4State.beatFxIdx = (flx4State.beatFxIdx - 1 + FLX4_FX_LIST.length) % FLX4_FX_LIST.length;
                const fxLabel = FLX4_FX_LIST[flx4State.beatFxIdx].replace('_', ' ').toUpperCase();
                for (const id of getFLX4BeatFxTargetDecks()) {
                    decks[id].syncLockMsg = `🎛 BEAT FX : ${fxLabel}`;
                    decks[id].syncLockUntil = performance.now() + 1800;
                }
                syncFLX4Leds();
            } else if (d1 === 0x4A) {
                flx4State.beatFxDivIdx = Math.max(0, flx4State.beatFxDivIdx - 1);
                applyFLX4BeatFxParams();
            } else if (d1 === 0x4B) {
                flx4State.beatFxDivIdx = Math.min(FLX4_BEAT_DIVS.length - 1, flx4State.beatFxDivIdx + 1);
                applyFLX4BeatFxParams();
            } else if (d1 === 0x47) {
                const fxName = FLX4_FX_LIST[flx4State.beatFxIdx];
                const targets = getFLX4BeatFxTargetDecks();
                const turnOn = !targets.some(t => decks[t].fxActive[fxName]);
                for (const t of targets) toggleEffect(t, fxName, turnOn);
                applyFLX4BeatFxParams();
                syncFLX4Leds();
            } else if (d1 === 0x43) {
                for (const id of ['a', 'b']) {
                    for (const fx of FLX4_FX_LIST) {
                        if (decks[id].fxActive[fx]) toggleEffect(id, fx, false);
                    }
                }
                syncFLX4Leds();
            }
            return;
        }

        // ---------------------------------------------------------------------
        // 3. DECK A / B CONTINUOUS CONTROLS & JOG WHEELS (0xB0 = A, 0xB1 = B)
        // ---------------------------------------------------------------------
        if (status === 0xB0 || status === 0xB1) {
            const id = status === 0xB0 ? 'a' : 'b';
            if (d1 === 0x22 || d1 === 0x23) {
                handleFLX4JogTurn(id, d2 - 64, d1 === 0x22 ? 'platter' : 'bend');
            } else if (d1 === 0x21) {
                handleFLX4JogTurn(id, d2 - 64, 'bend');
            } else if (d1 === 0x29) {
                handleFLX4JogTurn(id, d2 - 64, 'search');
            } else if (d1 === 0x00 || d1 === 0x20) {
                receiveFLX414Bit(`tempo_${id}`, d1 === 0x00, d2, 0x40, (full) => applyFLX4Tempo14(id, full));
            } else if (d1 === 0x13 || d1 === 0x33) {
                receiveFLX414Bit(`vol_${id}`, d1 === 0x13, d2, 0x7F, (full) => setDeckChannelVolume(id, full / 16383.0));
            } else if (d1 === 0x04 || d1 === 0x24) {
                receiveFLX414Bit(`trim_${id}`, d1 === 0x04, d2, 0x40, (full) => applyFLX4Trim14(id, full));
            } else if (d1 === 0x07 || d1 === 0x27) {
                receiveFLX414Bit(`eq_hi_${id}`, d1 === 0x07, d2, 0x40, (full) => applyFLX4Eq14(id, 'High', full));
            } else if (d1 === 0x0B || d1 === 0x2B) {
                receiveFLX414Bit(`eq_mid_${id}`, d1 === 0x0B, d2, 0x40, (full) => applyFLX4Eq14(id, 'Mid', full));
            } else if (d1 === 0x0F || d1 === 0x2F) {
                receiveFLX414Bit(`eq_low_${id}`, d1 === 0x0F, d2, 0x40, (full) => applyFLX4Eq14(id, 'Low', full));
            }
            return;
        }

        // ---------------------------------------------------------------------
        // 4. DECK A / B BUTTONS, LOOPS & PAD MODE SELECTORS (0x90 = A, 0x91 = B)
        // ---------------------------------------------------------------------
        if (status === 0x90 || status === 0x91) {
            const id = status === 0x90 ? 'a' : 'b';
            const d = decks[id];

            if (d1 === 0x3F) {
                flx4State.shift[id] = d2 > 0;
                return;
            }
            if (d1 === 0x36 || d1 === 0x67) {
                const touched = d2 > 0;
                flx4State.jogTouched[id] = touched;
                if (d.loopActive && (flx4State.loopAdjustIn[id] || flx4State.loopAdjustOut[id])) return;
                if (touched) {
                    if (isDeckPlaying(d) && !autoSession.active) {
                        flx4State.jogWasPlaying[id] = true;
                        stopManualAudioSource(id, true);
                    } else {
                        flx4State.jogWasPlaying[id] = false;
                    }
                } else if (flx4State.jogWasPlaying[id] && !autoSession.active && d.track) {
                    flx4State.jogWasPlaying[id] = false;
                    if (d.audioBuffer && ctx) {
                        startManualAudioSource(id, d.manualOffset || 0, ctx.currentTime + 0.014);
                    } else if (d.audio) {
                        d.audio.play().catch(() => {});
                        d.playing = true;
                        setPlayBtnState(id, '⏸ PAUSE', true);
                    }
                }
                return;
            }
            if (d1 === 0x0C) {
                handleFLX4CueButton(id, d2 > 0);
                return;
            }

            if (d2 === 0) return;

            if (d1 === 0x0B) {
                // PLAY/PAUSE (with Cue-Play latch if pressed while holding CUE!)
                if (flx4State.cuePreviewing[id]) {
                    flx4State.cuePreviewing[id] = false;
                    setPlayBtnState(id, '⏸ PAUSE', true);
                    syncFLX4Leds();
                } else {
                    togglePlay(id);
                }
            } else if (d1 === 0x0E) {
                // SHIFT + PLAY/PAUSE -> Stutter restart from 00:00
                seekManualDeck(id, 0);
                if (!isDeckPlaying(d)) togglePlay(id);
            } else if (d1 === 0x48) {
                // SHIFT + CUE -> Return to 00:00 (CUE-INIT)
                document.getElementById(`${id}-cue-init`).click();
            } else if (d1 === 0x54) {
                toggleDeckPFL(id);
            } else if (d1 === 0x68) {
                const otherId = id === 'a' ? 'b' : 'a';
                alignDeckPhaseOnly(id, otherId);
            } else if (d1 === 0x58) {
                const syncBtn = document.getElementById(`${id}-sync`);
                if (syncBtn && syncBtn.classList.contains('synced')) {
                    syncBtn.classList.remove('synced');
                    armFLX4TempoSoftTakeover(id);
                    syncFLX4Leds();
                    d.syncLockMsg = '🔓 SYNC DÉSACTIVÉ — Tempo libre';
                    d.syncLockUntil = performance.now() + 1600;
                } else {
                    syncDeckBPM(id);
                }
            } else if (d1 === 0x5C) {
                activeMasterDeck = id;
                updateMasterIndicator();
                renderLibraryRows();
                d.syncLockMsg = `👑 DECK ${id.toUpperCase()} DÉFINI MAÎTRE`;
                d.syncLockUntil = performance.now() + 2000;
            } else if (d1 === 0x60) {
                const curIdx = FLX4_TEMPO_RANGES.indexOf(d.tempoRange || 0.16);
                const nextRange = FLX4_TEMPO_RANGES[(curIdx + 1) % FLX4_TEMPO_RANGES.length];
                d.tempoRange = nextRange;
                d.syncLockMsg = `🎚 PLAGE TEMPO : ±${Math.round(nextRange * 100)}%`;
                d.syncLockUntil = performance.now() + 2000;
            } else if (d1 === 0x10) {
                // LOOP IN
                if (d.track && !autoSession.active) {
                    const pos = getDeckPosition(d);
                    d.loopStart = d.audioBuffer ? findBeatFromGrid(d, pos, false, 0) : pos;
                    d.loopInPending = true;
                    d.syncLockMsg = `🟢 LOOP IN : ${fmtTime(d.loopStart)}`;
                    d.syncLockUntil = performance.now() + 1800;
                    syncFLX4Leds();
                }
            } else if (d1 === 0x14) {
                // 4-BEAT AUTO LOOP (long press on LOOP IN)
                toggleFLX4BeatLoop(id, 4);
            } else if (d1 === 0x11) {
                // LOOP OUT
                if (d.track && !autoSession.active) {
                    const pos = getDeckPosition(d);
                    const endPos = d.audioBuffer ? findBeatFromGrid(d, pos, false, d.loopStart + 0.08) : pos;
                    if (endPos > d.loopStart + 0.08) {
                        setFLX4DeckLoopRange(id, d.loopStart, endPos, null);
                    }
                }
            } else if (d1 === 0x4D || d1 === 0x50) {
                // RELOOP / EXIT
                if (d.loopActive) {
                    clearFLX4DeckLoop(id);
                    if (d1 === 0x50 && isDeckPlaying(d)) stopManualAudioSource(id, true);
                } else if (d.loopEnd > d.loopStart + 0.08) {
                    setFLX4DeckLoopRange(id, d.loopStart, d.loopEnd, d.beatLoopSize);
                    seekManualDeck(id, d.loopStart);
                } else {
                    toggleFLX4BeatLoop(id, 4);
                }
            } else if (d1 === 0x4C) {
                if (d.loopActive) {
                    flx4State.loopAdjustIn[id] = !flx4State.loopAdjustIn[id];
                    flx4State.loopAdjustOut[id] = false;
                }
            } else if (d1 === 0x4E) {
                if (d.loopActive) {
                    flx4State.loopAdjustOut[id] = !flx4State.loopAdjustOut[id];
                    flx4State.loopAdjustIn[id] = false;
                }
            } else if (d1 === 0x51) {
                scaleFLX4ActiveLoop(id, 0.5);
            } else if (d1 === 0x53) {
                scaleFLX4ActiveLoop(id, 2.0);
            } else if (d1 === 0x3E) {
                beatjumpFLX4Deck(id, -32);
            } else if (d1 === 0x3D) {
                beatjumpFLX4Deck(id, 32);
            } else if (d1 === 0x1B) {
                flx4State.padMode[id] = 'hotcue';
                syncFLX4Leds();
            } else if (d1 === 0x69) {
                flx4State.padMode[id] = 'keyboard';
                syncFLX4Leds();
            } else if (d1 === 0x1E) {
                flx4State.padMode[id] = 'padfx1';
                syncFLX4Leds();
            } else if (d1 === 0x6B) {
                flx4State.padMode[id] = 'padfx2';
                syncFLX4Leds();
            } else if (d1 === 0x20) {
                flx4State.padMode[id] = 'beatjump';
                syncFLX4Leds();
            } else if (d1 === 0x6D) {
                flx4State.padMode[id] = 'beatloop';
                syncFLX4Leds();
            } else if (d1 === 0x22) {
                flx4State.padMode[id] = 'sampler';
                syncFLX4Leds();
            } else if (d1 === 0x6F) {
                flx4State.padMode[id] = 'keyshift';
                syncFLX4Leds();
            }
            return;
        }

        // ---------------------------------------------------------------------
        // 5. PERFORMANCE PADS (0x97/0x98 = Deck A, 0x99/0x9A = Deck B)
        // ---------------------------------------------------------------------
        if (status >= 0x97 && status <= 0x9A) {
            const id = (status === 0x97 || status === 0x98) ? 'a' : 'b';
            const shifted = (status === 0x98 || status === 0x9A) || flx4State.shift[id];
            const d = decks[id];

            // Pad FX1 mode (0x10..0x17): momentary FX (pads 1-4) & Loop Roll (pads 5-8)
            if (d1 >= 0x10 && d1 <= 0x17) {
                const padIdx = d1 - 0x10;
                if (padIdx < 4) {
                    const fxName = FLX4_FX_LIST[padIdx];
                    if (shifted && d2 > 0) {
                        toggleEffect(id, fxName);
                    } else {
                        toggleEffect(id, fxName, d2 > 0);
                    }
                } else {
                    const rollBeats = [0.25, 0.5, 1, 2][padIdx - 4];
                    if (d2 > 0) {
                        flx4State.padRollActive[id] = true;
                        toggleFLX4BeatLoop(id, rollBeats);
                    } else if (flx4State.padRollActive[id]) {
                        flx4State.padRollActive[id] = false;
                        clearFLX4DeckLoop(id);
                    }
                }
                syncFLX4Leds();
                return;
            }

            if (d2 === 0) return;

            // Hot Cue mode (0x00..0x07)
            if (d1 >= 0x00 && d1 <= 0x07) {
                const padIdx = d1 - 0x00;
                if (!d.track || autoSession.active) return;
                if (shifted) {
                    d.hotcues[padIdx] = null;
                    drawWaveform(d);
                    syncFLX4Leds();
                } else if (typeof d.hotcues[padIdx] === 'number') {
                    seekManualDeck(id, d.hotcues[padIdx]);
                    drawWaveform(d);
                    drawDualScrollingWaveform();
                } else {
                    const pos = getDeckPosition(d);
                    d.hotcues[padIdx] = d.audioBuffer ? findBeatFromGrid(d, pos, false, 0) : pos;
                    drawWaveform(d);
                    syncFLX4Leds();
                }
                return;
            }

            // Beat Jump mode (0x20..0x27)
            if (d1 >= 0x20 && d1 <= 0x27) {
                const padIdx = d1 - 0x20;
                if (shifted && padIdx === 6) {
                    flx4State.beatjumpMult[id] = Math.max(0.125, flx4State.beatjumpMult[id] * 0.5);
                } else if (shifted && padIdx === 7) {
                    flx4State.beatjumpMult[id] = Math.min(8, flx4State.beatjumpMult[id] * 2.0);
                } else {
                    beatjumpFLX4Deck(id, FLX4_BEATJUMP_BASE[padIdx] * flx4State.beatjumpMult[id]);
                }
                return;
            }

            // Beat Loop mode (0x60..0x67)
            if (d1 >= 0x60 && d1 <= 0x67) {
                const padIdx = d1 - 0x60;
                toggleFLX4BeatLoop(id, FLX4_BEATLOOP_SIZES[padIdx]);
                return;
            }

            // Sampler / Studio Action Pads (0x30..0x37)
            if (d1 >= 0x30 && d1 <= 0x37) {
                const padIdx = d1 - 0x30;
                if (padIdx < 4) {
                    toggleEffect(id, FLX4_FX_LIST[padIdx], shifted ? false : null);
                } else if (padIdx === 4 && d.track) {
                    seekManualDeck(id, getEffectiveIntroSec(d, getDeckDuration(d)));
                } else if (padIdx === 5 && d.track) {
                    seekManualDeck(id, getEffectiveOutroSec(d, getDeckDuration(d)));
                } else if (padIdx === 6) {
                    alignDeckPhaseOnly(id, id === 'a' ? 'b' : 'a');
                } else if (padIdx === 7) {
                    if (autoSession.active) triggerPixelAutoMixNow();
                    else triggerMixNow();
                }
                syncFLX4Leds();
            }
        }
    }

    function disconnectFLX4() {
        if (flx4State.sse) {
            try { flx4State.sse.close(); } catch (_) {}
            flx4State.sse = null;
        }
        if (flx4State.midiIn) {
            flx4State.midiIn.onmidimessage = null;
            flx4State.midiIn = null;
        }
        flx4State.midiOut = null;
        if (flx4State.keepAliveTimer) {
            clearInterval(flx4State.keepAliveTimer);
            flx4State.keepAliveTimer = null;
        }
        flx4State.connected = false;
        flx4State.transport = '';
        flx4State.ledCache = {};
        flx4State.lastVuSent = { a: -1, b: -1 };
        updateFLX4ButtonUI(false);
    }

    async function connectFLX4BackendSSE() {
        try {
            const stRes = await fetch('/api/dj/midi/flx4/status');
            if (!stRes.ok) return false;
            const st = await stRes.json();
            if (!st.found) return false;
            if (!st.readable && !st.active) {
                updateFLX4ButtonUI(false, '🎛 FLX4 occupée (fermer Mixxx)');
                return false;
            }

            disconnectFLX4();
            return await new Promise((resolve) => {
                let settled = false;
                const sse = new EventSource('/api/dj/midi/flx4/events');
                flx4State.sse = sse;
                flx4State.transport = 'backend';

                sse.onopen = () => {
                    flx4State.connected = true;
                    flx4State.ledCache = {};
                    updateFLX4ButtonUI(true, '🎛 FLX4 (USB)');
                    setTimeout(() => {
                        notifyFLX4TrackLoaded('a');
                        notifyFLX4TrackLoaded('b');
                        syncFLX4Leds(true);
                    }, 120);
                    if (!settled) { settled = true; resolve(true); }
                };
                sse.onmessage = (ev) => {
                    try {
                        const data = JSON.parse(ev.data);
                        if (data && Array.isArray(data.messages)) {
                            for (const m of data.messages) processFLX4MIDIMessage(m);
                        }
                    } catch (_) {}
                };
                sse.onerror = () => {
                    disconnectFLX4();
                    if (!settled) { settled = true; resolve(false); }
                };
            });
        } catch (_) {
            return false;
        }
    }

    async function connectFLX4WebMIDI(interactive = false) {
        if (!navigator.requestMIDIAccess) {
            if (interactive) alert('WebMIDI non supporté par ce navigateur et port ALSA RawMIDI indisponible.');
            return false;
        }
        try {
            let access = null;
            try {
                access = await navigator.requestMIDIAccess({ sysex: true });
            } catch (_) {
                access = await navigator.requestMIDIAccess({ sysex: false });
            }
            flx4State.midiAccess = access;

            let foundIn = null;
            let foundOut = null;
            for (const inp of access.inputs.values()) {
                if (/flx4/i.test(inp.name || '')) { foundIn = inp; break; }
            }
            for (const out of access.outputs.values()) {
                if (/flx4/i.test(out.name || '')) { foundOut = out; break; }
            }
            if (!foundIn) {
                if (interactive) alert('Pioneer DDJ-FLX4 non détectée en MIDI. Vérifie le câble USB-C (port 💻) et que Mixxx est fermé.');
                return false;
            }

            disconnectFLX4();
            flx4State.midiAccess = access;
            flx4State.midiIn = foundIn;
            flx4State.midiOut = foundOut;
            flx4State.transport = 'webmidi';
            flx4State.connected = true;
            flx4State.ledCache = {};

            foundIn.onmidimessage = (ev) => {
                if (ev && ev.data) processFLX4MIDIMessage(ev.data);
            };

            if (foundOut) {
                if (access.sysexEnabled) {
                    try { foundOut.send(FLX4_KEEPALIVE_SYSEX); } catch (_) {}
                    flx4State.keepAliveTimer = setInterval(() => {
                        if (flx4State.midiOut) {
                            try { flx4State.midiOut.send(FLX4_KEEPALIVE_SYSEX); } catch (_) {}
                        }
                    }, 200);
                }
                notifyFLX4TrackLoaded('a');
                notifyFLX4TrackLoaded('b');
                syncFLX4Leds(true);
            }

            access.onstatechange = (ev) => {
                if (ev.port && /flx4/i.test(ev.port.name || '') && ev.port.state === 'disconnected') {
                    disconnectFLX4();
                }
            };

            updateFLX4ButtonUI(true, '🎛 FLX4 (WebMIDI)');
            return true;
        } catch (err) {
            if (interactive) alert(`Connexion WebMIDI DDJ-FLX4 échouée : ${err.message || err}`);
            return false;
        }
    }

    async function initPioneerFLX4MIDI() {
        const okBackend = await connectFLX4BackendSSE();
        if (!okBackend) {
            await connectFLX4WebMIDI(false);
        }
        if (!flx4State.hotplugTimer) {
            flx4State.hotplugTimer = setInterval(async () => {
                if (!flx4State.connected) {
                    await connectFLX4BackendSSE();
                }
            }, 4000);
        }
    }

    const flx4MidiBtn = document.getElementById('flx4-midi-btn');
    if (flx4MidiBtn) {
        flx4MidiBtn.onclick = async () => {
            if (flx4State.connected) {
                disconnectFLX4();
                return;
            }
            const ok = await connectFLX4BackendSSE();
            if (!ok) await connectFLX4WebMIDI(true);
        };
    }

    // --- yt-dlp HQ Search (FLAC / MP3 320 kbps), Advanced Thematic Hits Scraper & Same-BPM 10-Track Block Builder ---
    const ytStudioState = {
        mode: 'track', // 'track' | 'discover' | 'block'
        blockTimer: null,
        lastBlockFolder: '',
        lastSyncedDone: 0,
        downloadedByUrl: {},
        targetCamelot: '',
        previewAudio: null,
        previewBtn: null,
    };

    function stopDiscoverPreview() {
        if (ytStudioState.previewAudio) {
            try {
                ytStudioState.previewAudio.pause();
                ytStudioState.previewAudio.src = '';
            } catch (_) {}
            ytStudioState.previewAudio = null;
        }
        if (ytStudioState.previewBtn) {
            ytStudioState.previewBtn.classList.remove('playing');
            ytStudioState.previewBtn.textContent = '▶';
            ytStudioState.previewBtn = null;
        }
    }

    function buildYTPreviewFallbackUrl(item) {
        if (!item) return '';
        if (item.url) return `/api/dj/yt/preview?url=${encodeURIComponent(item.url)}`;
        const q = item.yt_query || item.display_title || item.title || '';
        return q ? `/api/dj/yt/preview?q=${encodeURIComponent(q)}` : '';
    }

    function toggleDiscoverPreview(item, btnEl) {
        if (!item) return;
        const wasSame = ytStudioState.previewBtn === btnEl;
        stopDiscoverPreview();
        if (wasSame) return;

        const primaryUrl = item.preview_url || '';
        const fallbackUrl = buildYTPreviewFallbackUrl(item);
        const startUrl = primaryUrl || fallbackUrl;
        if (!startUrl) return;

        const audio = new Audio(startUrl);
        audio.volume = 0.85;
        ytStudioState.previewAudio = audio;
        ytStudioState.previewBtn = btnEl;
        let triedFallback = !primaryUrl;
        if (btnEl) {
            btnEl.classList.add('playing');
            btnEl.textContent = primaryUrl ? '⏹' : '⏳';
        }
        audio.onplaying = () => {
            if (ytStudioState.previewBtn === btnEl && btnEl) btnEl.textContent = '⏹';
        };
        audio.onended = () => stopDiscoverPreview();
        audio.onerror = () => {
            if (!triedFallback && fallbackUrl && ytStudioState.previewAudio === audio) {
                triedFallback = true;
                if (btnEl) btnEl.textContent = '⏳';
                audio.src = fallbackUrl;
                audio.play().catch(() => stopDiscoverPreview());
                return;
            }
            stopDiscoverPreview();
        };
        audio.play().catch(() => {
            if (!triedFallback && fallbackUrl && ytStudioState.previewAudio === audio) {
                triedFallback = true;
                if (btnEl) btnEl.textContent = '⏳';
                audio.src = fallbackUrl;
                audio.play().catch(() => stopDiscoverPreview());
                return;
            }
            stopDiscoverPreview();
        });
    }

    let ytStatusAutoHideTimer = null;

    function setYTStatus(msg, isError = false, trackForActions = null) {
        const el = document.getElementById('yt-dlp-status');
        if (!el) return;
        if (ytStatusAutoHideTimer) {
            clearTimeout(ytStatusAutoHideTimer);
            ytStatusAutoHideTimer = null;
        }
        if (!msg) {
            el.classList.add('hidden');
            el.innerHTML = '';
            return;
        }
        el.innerHTML = '';
        const span = document.createElement('span');
        span.textContent = msg;
        el.appendChild(span);

        const actions = document.createElement('span');
        actions.className = 'yt-status-actions';
        if (trackForActions && trackForActions.path) {
            actions.innerHTML = `
                <button type="button" class="prelisten-btn" title="Pré-écouter au casque">🎧</button>
                <button type="button" class="load-btn-a" title="Charger sur le deck libre (A ou B)">▶ Charger sur deck libre</button>
                <button type="button" class="ctrl-btn small-btn yt-status-close" title="Fermer">✕</button>
            `;
            actions.querySelector('.prelisten-btn').onclick = () => toggleLibraryPrelisten(trackForActions);
            actions.querySelector('.load-btn-a').onclick = () => loadTrackOnAvailableDeck(trackForActions);
        } else {
            actions.innerHTML = `<button type="button" class="ctrl-btn small-btn yt-status-close" title="Fermer ce message">✕</button>`;
        }
        actions.querySelector('.yt-status-close').onclick = () => setYTStatus('');
        el.appendChild(actions);

        el.classList.toggle('error', !!isError);
        el.classList.remove('hidden');

        // Auto-clear transient error banners after 12s (unless they carry track action buttons)
        if (isError && !trackForActions) {
            ytStatusAutoHideTimer = setTimeout(() => {
                setYTStatus('');
            }, 12000);
        }
    }

    function setYTMode(mode) {
        const norm = (mode === 'block' || mode === 'discover') ? mode : 'track';
        ytStudioState.mode = norm;
        const isBlock = norm === 'block';
        const isDiscover = norm === 'discover';
        const btnTrack = document.getElementById('yt-mode-track');
        const btnDiscover = document.getElementById('yt-mode-discover');
        const btnBlock = document.getElementById('yt-mode-block');
        const optsEl = document.getElementById('yt-block-opts');
        const strictWrap = document.getElementById('yt-discover-strict-wrap');
        const countEl = document.getElementById('yt-dlp-count');
        const qInput = document.getElementById('yt-dlp-query');
        const goBtn = document.getElementById('yt-dlp-go-btn');
        const presetsLabel = document.getElementById('yt-presets-label');
        if (btnTrack) btnTrack.classList.toggle('active', norm === 'track');
        if (btnDiscover) btnDiscover.classList.toggle('active', isDiscover);
        if (btnBlock) btnBlock.classList.toggle('active', isBlock);
        if (optsEl) optsEl.classList.toggle('hidden', !(isBlock || isDiscover));
        if (strictWrap) strictWrap.classList.toggle('hidden', !isDiscover);
        if (countEl) countEl.classList.toggle('hidden', !isBlock);
        if (presetsLabel) {
            presetsLabel.textContent = isBlock ? 'Blocs rapides :' : 'Idées & thèmes rapides :';
        }
        if (qInput) {
            if (isDiscover) {
                qInput.placeholder = 'Mot-clé thématique (ex: Italo Disco 80s, French Touch, Afro House, Funk 80s, Eurodance 90s...)';
            } else if (isBlock) {
                qInput.placeholder = 'Thème du bloc (ex: Italo Disco 80s, Afro House, Concierto Discoteque...)';
            } else {
                qInput.placeholder = 'Rechercher sur YouTube (yt-dlp) ou coller une URL : Artiste - Titre...';
            }
        }
        if (goBtn) {
            if (isDiscover) goBtn.textContent = '🔥 Chercher Hits & BPM';
            else if (isBlock) goBtn.textContent = '🚀 Générer bloc 10 titres';
            else goBtn.textContent = '🔍 Rechercher yt-dlp';
        }
    }

    function syncDeckBPMForSearch() {
        const masterDeck = decks[activeMasterDeck] && decks[activeMasterDeck].track
            ? decks[activeMasterDeck]
            : (decks.a && decks.a.track ? decks.a : (decks.b && decks.b.track ? decks.b : null));
        if (!masterDeck || !masterDeck.track) {
            setYTStatus('⚠️ Aucune piste chargée sur Deck A ou Deck B pour caler le BPM.', true);
            return;
        }
        const tr = masterDeck.track;
        const liveBpm = Number(masterDeck.currentBpm || tr.bpm || 0);
        const bpmEl = document.getElementById('yt-dlp-bpm');
        if (bpmEl && liveBpm > 0) {
            bpmEl.value = String(Math.round(liveBpm));
        }
        ytStudioState.targetCamelot = tr.camelot || '';
        const camTxt = ytStudioState.targetCamelot ? ` • Clé ${ytStudioState.targetCamelot}` : '';
        setYTStatus(`🎯 Tempo calé sur Deck ${masterDeck.id.toUpperCase()} : ~${Math.round(liveBpm)} BPM${camTxt} (${tr.title || 'Piste'})`);
    }

    function setDeckDownloadProgress(id, pct, message, isError = false) {
        if (!id) return;
        const wrap = document.getElementById(`${id}-dl-progress`);
        const label = document.getElementById(`${id}-dl-label`);
        const pctEl = document.getElementById(`${id}-dl-pct`);
        const fill = document.getElementById(`${id}-dl-fill`);
        if (!wrap) return;
        const clamped = Math.max(0, Math.min(100, Math.round(Number(pct) || 0)));
        if (label) label.textContent = message || '⬇ Téléchargement en cours...';
        if (pctEl) pctEl.textContent = isError ? 'ERR' : `${clamped}%`;
        if (fill) fill.style.width = `${isError ? 100 : clamped}%`;
        wrap.classList.toggle('error', !!isError);
        wrap.classList.remove('hidden');
    }

    function clearDeckDownloadProgress(id) {
        if (!id) return;
        const wrap = document.getElementById(`${id}-dl-progress`);
        if (wrap) {
            wrap.classList.add('hidden');
            wrap.classList.remove('error');
        }
        const fill = document.getElementById(`${id}-dl-fill`);
        if (fill) fill.style.width = '0%';
    }

    function pickAvailableDeckId() {
        const busyA = isDeckPlaying(decks.a) || !!decks.a.downloading;
        const busyB = isDeckPlaying(decks.b) || !!decks.b.downloading;
        if (busyA && busyB) return '';
        if (busyA && !busyB) return 'b';
        if (busyB && !busyA) return 'a';
        if (!decks.a.track) return 'a';
        if (!decks.b.track) return 'b';
        return activeMasterDeck === 'a' ? 'b' : 'a';
    }

    async function loadTrackOnAvailableDeck(tr) {
        if (!tr) return;
        const targetId = pickAvailableDeckId();
        if (!targetId) {
            setYTStatus(
                `⚠️ Deck A et Deck B jouent — « ${tr.title || 'Piste'} » est prêt : mets un deck en pause puis clique sur ▶ Charger.`,
                true,
                tr
            );
            return;
        }
        const ok = await loadTrackToDeck(targetId, tr, true);
        if (ok) {
            setYTStatus(
                `✅ ${tr.title || 'Piste'} (${Number(tr.bpm || 0).toFixed(1)} BPM • ${tr.camelot || '?'}) chargé sur Deck ${targetId.toUpperCase()}`,
                false,
                tr
            );
        }
    }

    function getYTItemCacheKey(item) {
        return (item && (item.url || item.yt_query || item.display_title || item.title)) || '';
    }

    function renderYTResultRowActions(row, item, isDiscoverItem = false) {
        const actionsEl = row && row.querySelector('.yt-result-actions');
        if (!actionsEl) return;
        const cacheKey = getYTItemCacheKey(item);
        const cached = ytStudioState.downloadedByUrl[cacheKey];
        const previewBtnHtml = `<button type="button" class="ctrl-btn small-btn disc-preview-btn" title="${item.preview_url ? 'Écouter un extrait 30s instantané' : 'Pré-écouter le flux audio YouTube avant de télécharger'}">▶</button>`;
        const ytVariantBtnHtml = isDiscoverItem
            ? `<button type="button" class="ctrl-btn small-btn disc-yt-search-btn" title="Voir toutes les versions YouTube (Extended / Club Mix)">🔍 YT</button>`
            : '';

        if (cached && cached.path) {
            actionsEl.innerHTML = `
                <span class="mono" style="font-size:0.7rem;color:#6ee7b7;align-self:center;">✓ ${Number(cached.bpm || 0).toFixed(1)} BPM</span>
                <button type="button" class="prelisten-btn" title="Pré-écouter au casque">🎧</button>
                <button type="button" class="load-btn-a yt-dl-auto" title="Charger sur le deck disponible (A ou B) sans retélécharger">▶ Charger</button>
            `;
            actionsEl.querySelector('.prelisten-btn').onclick = () => toggleLibraryPrelisten(cached);
            actionsEl.querySelector('.yt-dl-auto').onclick = () => loadTrackOnAvailableDeck(cached);
        } else {
            actionsEl.innerHTML = `
                ${previewBtnHtml}
                ${ytVariantBtnHtml}
                <button type="button" class="ctrl-btn small-btn yt-dl-only" title="Télécharger depuis YouTube via yt-dlp en qualité Hi-Fi (FLAC / MP3 320)">⬇ HF</button>
                <button type="button" class="load-btn-a yt-dl-auto" title="Télécharger en qualité Hi-Fi (yt-dlp) et charger automatiquement sur le deck disponible">⬇ Charger</button>
            `;
            actionsEl.querySelector('.yt-dl-only').onclick = () => downloadSingleYTTrack(item, false, row, isDiscoverItem);
            actionsEl.querySelector('.yt-dl-auto').onclick = () => downloadSingleYTTrack(item, true, row, isDiscoverItem);
            const ytBtn = actionsEl.querySelector('.disc-yt-search-btn');
            if (ytBtn) {
                ytBtn.onclick = () => {
                    stopDiscoverPreview();
                    const qInput = document.getElementById('yt-dlp-query');
                    if (qInput) qInput.value = item.yt_query || item.display_title || item.title || '';
                    setYTMode('track');
                    runYTSearch();
                };
            }
        }
        const prevBtn = actionsEl.querySelector('.disc-preview-btn');
        if (prevBtn) {
            prevBtn.onclick = () => toggleDiscoverPreview(item, prevBtn);
        }
    }

    async function downloadSingleYTTrack(item, autoLoad = false, rowEl = null, isDiscoverItem = false) {
        const cacheKey = getYTItemCacheKey(item);
        const existing = ytStudioState.downloadedByUrl[cacheKey];
        if (existing && existing.path) {
            if (autoLoad) {
                await loadTrackOnAvailableDeck(existing);
            } else {
                setYTStatus(
                    `✅ Déjà téléchargé : ${existing.title} — ${Number(existing.bpm || 0).toFixed(1)} BPM • ${existing.camelot || '?'}`,
                    false,
                    existing
                );
            }
            return;
        }

        stopDiscoverPreview();
        const fmt = (document.getElementById('yt-dlp-format') || {}).value || 'mp3_320';
        const selFolder = (document.getElementById('folder-select') || {}).value || '';
        const targetFolder = (selFolder && selFolder !== '__all__' && !selFolder.startsWith('/')) ? selFolder : '';
        const fmtLabel = fmt === 'flac' ? 'FLAC Lossless' : 'MP3 320 kbps';
        const displayTitle = item.display_title || item.title || item.yt_query || 'Piste';
        const chosenDeck = autoLoad ? pickAvailableDeckId() : '';
        const jobId = `dl_${Date.now()}_${Math.random().toString(36).slice(2, 7)}`;
        let pollTimer = null;
        let pollStopped = false;
        let prevDeckSnapshot = null;
        let pendingTrack = null;

        const applyDeckHeaderFromTrack = (dId, trObj) => {
            const titleEl = document.getElementById(`${dId}-title`);
            const artistEl = document.getElementById(`${dId}-artist`);
            const bpmEl = document.getElementById(`${dId}-bpm`);
            const keyEl = document.getElementById(`${dId}-key`);
            if (titleEl) titleEl.textContent = (trObj && trObj.title) ? trObj.title : 'Aucune piste';
            if (artistEl) artistEl.textContent = (trObj && (trObj.artist || trObj.folder)) ? (trObj.artist || trObj.folder) : '--';
            const bpmVal = Number((trObj && trObj.bpm) || 0);
            if (bpmEl) bpmEl.textContent = bpmVal > 0 ? `${bpmVal.toFixed(1)} BPM` : '--.- BPM';
            if (keyEl) keyEl.textContent = (trObj && (trObj.camelot || trObj.key)) ? (trObj.camelot || trObj.key) : '--';
            if (typeof updateConsoleCompactSummary === 'function') updateConsoleCompactSummary();
            if (decks[dId]) drawWaveform(decks[dId]);
        };

        if (chosenDeck && decks[chosenDeck]) {
            const dTarget = decks[chosenDeck];
            dTarget.downloading = true;

            // Immediately show the incoming track title/artist/BPM on the target deck during download
            let pendingTitle = (item && item.title) ? String(item.title).trim() : displayTitle;
            let pendingArtist = (item && (item.artist || item.channel)) ? String(item.artist || item.channel).trim() : '';
            if (!pendingArtist && displayTitle.includes(' - ')) {
                const sepIdx = displayTitle.indexOf(' - ');
                pendingArtist = displayTitle.slice(0, sepIdx).trim();
                pendingTitle = displayTitle.slice(sepIdx + 3).trim() || displayTitle;
            }
            if (!pendingArtist) pendingArtist = `Téléchargement ${fmtLabel}...`;
            const pendingBpm = Number((item && item.bpm) || 0);
            const pendingCamelot = (item && (item.camelot || item.key)) ? String(item.camelot || item.key) : '';

            prevDeckSnapshot = {
                track: dTarget.track ? { ...dTarget.track } : null,
                peaks: Array.isArray(dTarget.peaks) ? dTarget.peaks : [],
            };
            pendingTrack = {
                path: '',
                title: pendingTitle,
                artist: pendingArtist,
                folder: targetFolder || '',
                bpm: pendingBpm,
                camelot: pendingCamelot,
                key: (item && item.key) ? String(item.key) : '',
                duration: 0,
                downloading: true,
            };
            dTarget.track = pendingTrack;
            dTarget.peaks = [];
            applyDeckHeaderFromTrack(chosenDeck, pendingTrack);
            const elEl = document.getElementById(`${chosenDeck}-elapsed`);
            const remEl = document.getElementById(`${chosenDeck}-remaining`);
            if (elEl) elEl.textContent = '00:00';
            if (remEl) remEl.textContent = '-00:00';

            setDeckDownloadProgress(
                chosenDeck,
                6,
                `⬇ Téléchargement ${fmtLabel} : ${displayTitle}`
            );
            const pollProgress = async () => {
                if (pollStopped) return;
                try {
                    const pr = await fetch(`/api/dj/yt/download/status?job_id=${encodeURIComponent(jobId)}`);
                    if (pr.ok && !pollStopped) {
                        const st = await pr.json();
                        if (st && typeof st.pct === 'number') {
                            setDeckDownloadProgress(
                                chosenDeck,
                                st.pct,
                                st.message || `⬇ Téléchargement : ${displayTitle}`
                            );
                        }
                    }
                } catch (_) {}
                if (!pollStopped) {
                    pollTimer = setTimeout(pollProgress, 320);
                }
            };
            pollTimer = setTimeout(pollProgress, 300);
        }

        if (autoLoad && !chosenDeck) {
            setYTStatus('⚠️ Les deux platines A et B sont occupées : téléchargement Hi-Fi dans la bibliothèque en cours...');
        } else {
            const deckTag = chosenDeck ? ` → Deck ${chosenDeck.toUpperCase()}` : '';
            setYTStatus(`⬇ Téléchargement YouTube ${fmtLabel}${deckTag} : ${displayTitle}...`);
        }

        try {
            const payload = {
                url: item.url || '',
                query: item.yt_query || (!item.url ? displayTitle : ''),
                title: displayTitle,
                format: fmt,
                folder: targetFolder,
                job_id: jobId,
            };
            const res = await fetch('/api/dj/yt/download', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify(payload),
            });
            const data = await res.json();
            pollStopped = true;
            if (pollTimer) { clearTimeout(pollTimer); pollTimer = null; }

            if (!res.ok || data.status !== 'ok' || !data.track) {
                throw new Error(data.error || 'Échec du téléchargement yt-dlp');
            }
            const tr = data.track;
            ytStudioState.downloadedByUrl[cacheKey] = tr;
            if (rowEl) renderYTResultRowActions(rowEl, item, isDiscoverItem);

            if (chosenDeck) {
                setDeckDownloadProgress(chosenDeck, 98, `🎛 Chargement sur Deck ${chosenDeck.toUpperCase()} : ${tr.title}...`);
            }

            await loadFolders();
            const sel = document.getElementById('folder-select');
            if (sel && tr.folder && Array.from(sel.options).some(o => o.value === tr.folder)) {
                sel.value = tr.folder;
                localStorage.setItem('pixel_dj_folder', tr.folder);
            }
            await loadLibrary();
            const foundIdx = libraryTracks.findIndex(x => x.path === tr.path);
            if (foundIdx >= 0) {
                selectedLibraryIndex = foundIdx;
                renderLibraryRows();
            }

            let loadedLabel = '';
            let loadedIsWarn = false;
            if (autoLoad) {
                const targetId = (chosenDeck && !isDeckPlaying(decks[chosenDeck])) ? chosenDeck : pickAvailableDeckId();
                if (targetId && await loadTrackToDeck(targetId, tr, true)) {
                    loadedLabel = ` • chargé sur Deck ${targetId.toUpperCase()}`;
                } else if (!targetId) {
                    loadedLabel = ' • platines A & B en lecture : clique sur ▶ Charger quand un deck est libre';
                    loadedIsWarn = true;
                }
            }
            if (chosenDeck && decks[chosenDeck]) {
                const dTarget = decks[chosenDeck];
                dTarget.downloading = false;
                if (prevDeckSnapshot && dTarget.track === pendingTrack) {
                    dTarget.track = prevDeckSnapshot.track;
                    dTarget.peaks = prevDeckSnapshot.peaks;
                    applyDeckHeaderFromTrack(chosenDeck, dTarget.track);
                }
                clearDeckDownloadProgress(chosenDeck);
            }
            setYTStatus(
                `✅ Prêt (${(tr.format || fmt).toUpperCase()}) : ${tr.title} — ${Number(tr.bpm || 0).toFixed(1)} BPM • ${tr.camelot || '?'} dans « ${tr.folder} »${loadedLabel}`,
                loadedIsWarn,
                tr
            );
        } catch (err) {
            pollStopped = true;
            if (pollTimer) { clearTimeout(pollTimer); pollTimer = null; }
            if (chosenDeck && decks[chosenDeck]) {
                const dTarget = decks[chosenDeck];
                dTarget.downloading = false;
                if (prevDeckSnapshot && dTarget.track === pendingTrack) {
                    dTarget.track = prevDeckSnapshot.track;
                    dTarget.peaks = prevDeckSnapshot.peaks;
                    applyDeckHeaderFromTrack(chosenDeck, dTarget.track);
                }
                setDeckDownloadProgress(chosenDeck, 100, `❌ ${err.message || err}`, true);
                setTimeout(() => clearDeckDownloadProgress(chosenDeck), 4500);
            }
            setYTStatus(`❌ ${err.message || err}`, true);
        }
    }

    async function runMixDiscoverSearch() {
        const theme = ((document.getElementById('yt-dlp-query') || {}).value || '').trim();
        if (!theme) {
            setYTStatus('Saisissez un mot-clé thématique (ex: Italo Disco 80s, French Touch, Afro House).', true);
            return;
        }
        stopDiscoverPreview();
        const bpmVal = parseFloat((document.getElementById('yt-dlp-bpm') || {}).value || '0') || 0;
        const tolVal = parseFloat((document.getElementById('yt-dlp-tol') || {}).value || '4.5') || 4.5;
        const strictVal = !!((document.getElementById('yt-discover-strict') || {}).checked);
        const goBtn = document.getElementById('yt-dlp-go-btn');
        if (goBtn) goBtn.disabled = true;

        const bpmHint = bpmVal > 0 ? ` (~${Math.round(bpmVal)} BPM ±${tolVal})` : ' (BPM auto)';
        setYTStatus(`🔥 Scraping des sites DJ spécialisés (MixesDB, 1001Tracklists, Beatport/Traxsource, Deezer DJ, SongBPM) pour « ${theme} »${bpmHint}...`);

        try {
            const params = new URLSearchParams({
                theme,
                tol: String(tolVal),
                limit: '25',
            });
            if (bpmVal > 0) params.set('bpm', String(bpmVal));
            if (ytStudioState.targetCamelot) params.set('camelot', ytStudioState.targetCamelot);
            if (strictVal) params.set('strict', '1');

            const res = await fetch(`/api/dj/discover/search?${params.toString()}`);
            const data = await res.json();
            if (!res.ok || data.status !== 'ok') {
                throw new Error(data.error || 'Scraping thématique impossible');
            }

            const tracks = Array.isArray(data.tracks) ? data.tracks : [];
            const panel = document.getElementById('yt-dlp-results');
            const list = document.getElementById('yt-results-list');
            const titleEl = document.getElementById('yt-results-title');
            const metaEl = document.getElementById('yt-results-meta');

            const refBpm = Number(data.reference_bpm || 0);
            const compatCnt = Number(data.compatible_count || 0);
            const refTxt = refBpm > 0 ? ` • Tempo cible ~${refBpm.toFixed(0)} BPM (${compatCnt} compatibles)` : '';
            if (titleEl) {
                titleEl.textContent = `🔥 ${tracks.length} Hits DJ pour « ${data.theme || theme} »${refTxt} (${data.elapsed_sec || 0}s)`;
            }
            if (metaEl) {
                const activeSources = Array.isArray(data.sources_active) ? data.sources_active : [];
                metaEl.innerHTML = activeSources
                    .map(s => `<span class="disc-src-pill">${escapeHtml(s)}</span>`)
                    .join('');
            }

            if (list) {
                list.innerHTML = '';
                if (!tracks.length) {
                    list.innerHTML = '<div class="empty-msg" style="padding:12px;">Aucun titre trouvé pour ce thème. Essaie un mot-clé plus large ou décoche « Strict ».</div>';
                } else {
                    for (const item of tracks) {
                        const row = document.createElement('div');
                        row.className = 'yt-result-row';
                        const bpmNum = Number(item.bpm || 0);
                        const compatCls = item.bpm_compat || 'unknown';
                        const bpmBadge = bpmNum > 0
                            ? `<span class="disc-bpm-pill ${escapeHtml(compatCls)}" title="Compatibilité BPM : ${escapeHtml(compatCls)}">${bpmNum.toFixed(0)} BPM${(compatCls === 'exact' || compatCls === 'compatible') ? ' ✓' : ''}</span>`
                            : `<span class="disc-bpm-pill unknown">BPM ?</span>`;
                        const keyLabel = item.camelot || item.key || '';
                        const harmCls = item.harmonic_compat || '';
                        const keyBadge = keyLabel
                            ? `<span class="disc-key-pill ${escapeHtml(harmCls)}" title="Clé musicale / Camelot">${escapeHtml(keyLabel)}</span>`
                            : '';
                        const durTxt = item.duration_str && item.duration_str !== '--:--' ? `<span>${escapeHtml(item.duration_str)}</span>` : '';
                        const srcList = Array.isArray(item.source_details) && item.source_details.length
                            ? item.source_details.slice(0, 2)
                            : (Array.isArray(item.sources) ? item.sources.slice(0, 2) : []);
                        const srcHtml = srcList.map(s => `<span class="disc-src-pill">${escapeHtml(s)}</span>`).join('');

                        row.innerHTML = `
                            <div class="yt-result-info">
                                <span class="disc-hit-badge mono" title="Score Hit & Mixabilité DJ">🔥 ${Number(item.hit_score || 0)}</span>
                                ${item.thumbnail ? `<img class="yt-result-thumb" src="${escapeHtml(item.thumbnail)}" alt="">` : ''}
                                <div style="min-width:0;">
                                    <div class="yt-result-title">${escapeHtml(item.display_title || (item.artist + ' - ' + item.title))}</div>
                                    <div class="yt-result-sub mono">${bpmBadge}${keyBadge}${durTxt}${srcHtml}</div>
                                </div>
                            </div>
                            <div class="yt-result-actions"></div>
                        `;
                        renderYTResultRowActions(row, item, true);
                        list.appendChild(row);
                    }
                }
            }
            if (panel) panel.classList.remove('hidden');
            if (data.strict_fallback) {
                setYTStatus(`⚠️ Aucun titre strictement dans ±${tolVal} BPM : affichage des meilleurs Hits proches.`);
            } else {
                setYTStatus('');
            }
        } catch (err) {
            setYTStatus(`❌ ${err.message || err}`, true);
        } finally {
            if (goBtn) goBtn.disabled = false;
        }
    }

    async function runYTSearch() {
        const q = ((document.getElementById('yt-dlp-query') || {}).value || '').trim();
        if (!q) {
            setYTStatus('Saisissez un titre ou une URL YouTube à rechercher.', true);
            return;
        }
        stopDiscoverPreview();
        const goBtn = document.getElementById('yt-dlp-go-btn');
        if (goBtn) goBtn.disabled = true;
        setYTStatus(`🔍 Recherche yt-dlp en cours pour « ${q} »...`);

        try {
            const res = await fetch(`/api/dj/yt/search?q=${encodeURIComponent(q)}&limit=10`);
            const data = await res.json();
            if (!res.ok || data.status !== 'ok') {
                throw new Error(data.error || 'Recherche impossible');
            }
            const results = Array.isArray(data.results) ? data.results : [];
            const panel = document.getElementById('yt-dlp-results');
            const list = document.getElementById('yt-results-list');
            const titleEl = document.getElementById('yt-results-title');
            const metaEl = document.getElementById('yt-results-meta');
            if (titleEl) titleEl.textContent = `${results.length} résultat(s) yt-dlp pour « ${q} »`;
            if (metaEl) metaEl.innerHTML = '';
            if (list) {
                list.innerHTML = '';
                if (!results.length) {
                    list.innerHTML = '<div class="empty-msg" style="padding:12px;">Aucun résultat musical valide trouvé.</div>';
                } else {
                    for (const item of results) {
                        const row = document.createElement('div');
                        row.className = 'yt-result-row';
                        row.innerHTML = `
                            <div class="yt-result-info">
                                ${item.thumbnail ? `<img class="yt-result-thumb" src="${escapeHtml(item.thumbnail)}" alt="">` : ''}
                                <div style="min-width:0;">
                                    <div class="yt-result-title">${escapeHtml(item.title)}</div>
                                    <div class="yt-result-sub mono">${escapeHtml(item.channel || 'YouTube')} • ${escapeHtml(item.duration_str || '--:--')}</div>
                                </div>
                            </div>
                            <div class="yt-result-actions"></div>
                        `;
                        renderYTResultRowActions(row, item, false);
                        list.appendChild(row);
                    }
                }
            }
            if (panel) panel.classList.remove('hidden');
            setYTStatus('');
        } catch (err) {
            setYTStatus(`❌ ${err.message || err}`, true);
        } finally {
            if (goBtn) goBtn.disabled = false;
        }
    }

    function renderYTBlockStatus(st) {
        const bar = document.getElementById('yt-block-bar');
        const textEl = document.getElementById('yt-block-text');
        const fillEl = document.getElementById('yt-block-fill');
        const tracksEl = document.getElementById('yt-block-tracks');
        const openBtn = document.getElementById('yt-block-open-btn');
        const mixBtn = document.getElementById('yt-block-mix-btn');
        const stopBtn = document.getElementById('yt-block-stop-btn');
        const closeBtn = document.getElementById('yt-block-close-btn');
        if (!bar || !st || (!st.running && !st.finished && !st.theme)) return;

        bar.classList.remove('hidden');
        if (st.folder) ytStudioState.lastBlockFolder = st.folder;

        const total = Math.max(1, Number(st.total || 10));
        const done = Number(st.done || 0);
        const pct = Math.min(100, Math.round((done / total) * 100));
        if (fillEl) fillEl.style.width = `${pct}%`;

        const bpmTxt = st.anchor_bpm > 0 ? ` • ~${Number(st.anchor_bpm).toFixed(1)} BPM` : '';
        const skipTxt = st.skipped_bpm > 0 ? ` • ${st.skipped_bpm} écartés BPM` : '';
        if (textEl) {
            textEl.textContent = `${st.message || 'Génération en cours...'} (${done}/${total}${bpmTxt}${skipTxt})`;
        }

        if (stopBtn) stopBtn.classList.toggle('hidden', !st.running);
        if (closeBtn) closeBtn.classList.toggle('hidden', !!st.running);
        if (openBtn) openBtn.classList.toggle('hidden', done < 1 || !st.folder);
        if (mixBtn) mixBtn.classList.toggle('hidden', done < 1 || !st.folder);

        if (tracksEl) {
            tracksEl.innerHTML = '';
            for (const tr of st.tracks || []) {
                const pill = document.createElement('div');
                pill.className = 'yt-block-pill mono';
                const fmtTag = tr.format ? ` ${String(tr.format).toUpperCase()}` : '';
                pill.innerHTML = `
                    <span>${escapeHtml(tr.title || 'Titre')} (${Number(tr.bpm || 0).toFixed(1)} BPM • ${escapeHtml(tr.camelot || '?')}${escapeHtml(fmtTag)})</span>
                    <span class="yt-block-pill-actions">
                        <button type="button" class="prelisten-btn" title="Pré-écouter au casque">🎧</button>
                        <button type="button" class="load-btn-a yt-block-load-auto" title="Charger automatiquement sur le deck disponible (A ou B)">Charger</button>
                    </span>
                `;
                pill.querySelector('.prelisten-btn').onclick = () => toggleLibraryPrelisten(tr);
                pill.querySelector('.yt-block-load-auto').onclick = () => loadTrackOnAvailableDeck(tr);
                tracksEl.appendChild(pill);
            }
        }
    }

    async function syncFolderAndLibraryForBlock(folderName) {
        await loadFolders();
        if (folderName) {
            const sel = document.getElementById('folder-select');
            if (sel && Array.from(sel.options).some(o => o.value === folderName)) {
                sel.value = folderName;
                localStorage.setItem('pixel_dj_folder', folderName);
            }
        }
        await loadLibrary();
    }

    async function pollYTBlockStatus(initialOnly = false) {
        if (ytStudioState.blockTimer) {
            clearTimeout(ytStudioState.blockTimer);
            ytStudioState.blockTimer = null;
        }
        try {
            const res = await fetch('/api/dj/yt/block/status');
            if (!res.ok) return;
            const st = await res.json();
            if (st && (st.running || (!initialOnly && st.finished))) {
                renderYTBlockStatus(st);
            }
            const done = Number((st && st.done) || 0);
            // Make downloaded tracks immediately usable in the library as soon as the 1st track arrives
            if (st && done >= 1 && (done > ytStudioState.lastSyncedDone || (!initialOnly && st.finished && !st.running))) {
                ytStudioState.lastSyncedDone = done;
                if (!initialOnly) {
                    await syncFolderAndLibraryForBlock(st.folder);
                }
            }
            if (st && st.running) {
                ytStudioState.blockTimer = setTimeout(() => pollYTBlockStatus(false), 1600);
            }
        } catch (_) {}
    }

    async function startYTThemeBlock() {
        const theme = ((document.getElementById('yt-dlp-query') || {}).value || '').trim();
        if (!theme) {
            setYTStatus('Saisissez un thème musical pour générer un bloc de 10 titres.', true);
            return;
        }
        const bpmVal = parseFloat((document.getElementById('yt-dlp-bpm') || {}).value || '0') || 0;
        const tolVal = parseFloat((document.getElementById('yt-dlp-tol') || {}).value || '4.5') || 4.5;
        const countVal = parseInt((document.getElementById('yt-dlp-count') || {}).value || '10', 10) || 10;
        const fmtVal = (document.getElementById('yt-dlp-format') || {}).value || 'mp3_320';
        ytStudioState.lastSyncedDone = 0;
        setYTStatus('');

        try {
            const res = await fetch('/api/dj/yt/block/start', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({
                    theme,
                    target_bpm: bpmVal,
                    tolerance: tolVal,
                    count: countVal,
                    format: fmtVal,
                }),
            });
            const data = await res.json();
            if (!res.ok) {
                if (data && data.status) renderYTBlockStatus(data.status);
                throw new Error((data && data.error) || 'Impossible de lancer le bloc thématique');
            }
            if (data.job) renderYTBlockStatus(data.job);
            pollYTBlockStatus(false);
        } catch (err) {
            setYTStatus(`❌ ${err.message || err}`, true);
        }
    }

    function initYouTubeStudioSearch() {
        const btnTrack = document.getElementById('yt-mode-track');
        const btnDiscover = document.getElementById('yt-mode-discover');
        const btnBlock = document.getElementById('yt-mode-block');
        const syncDeckBtn = document.getElementById('yt-sync-deck-bpm');
        const goBtn = document.getElementById('yt-dlp-go-btn');
        const qInput = document.getElementById('yt-dlp-query');
        const closeRes = document.getElementById('yt-results-close');
        const stopBlockBtn = document.getElementById('yt-block-stop-btn');
        const closeBlockBtn = document.getElementById('yt-block-close-btn');
        const openBlockBtn = document.getElementById('yt-block-open-btn');
        const mixBlockBtn = document.getElementById('yt-block-mix-btn');

        const dispatchAction = () => {
            if (ytStudioState.mode === 'discover') runMixDiscoverSearch();
            else if (ytStudioState.mode === 'block') startYTThemeBlock();
            else runYTSearch();
        };

        if (btnTrack) btnTrack.onclick = () => setYTMode('track');
        if (btnDiscover) {
            btnDiscover.onclick = () => {
                setYTMode('discover');
                if (qInput && qInput.value.trim()) {
                    runMixDiscoverSearch();
                } else if (qInput) {
                    qInput.focus();
                }
            };
        }
        if (btnBlock) btnBlock.onclick = () => setYTMode('block');
        if (syncDeckBtn) syncDeckBtn.onclick = () => syncDeckBPMForSearch();
        if (goBtn) goBtn.onclick = dispatchAction;
        if (qInput) {
            qInput.addEventListener('keydown', (e) => {
                if (e.key === 'Enter') {
                    e.preventDefault();
                    dispatchAction();
                }
            });
        }
        if (closeRes) {
            closeRes.onclick = () => {
                stopDiscoverPreview();
                const p = document.getElementById('yt-dlp-results');
                if (p) p.classList.add('hidden');
            };
        }
        if (stopBlockBtn) {
            stopBlockBtn.onclick = async () => {
                setYTStatus('');
                try {
                    const res = await fetch('/api/dj/yt/block/stop', { method: 'POST' });
                    if (res.ok) {
                        const data = await res.json();
                        if (data && data.job) renderYTBlockStatus(data.job);
                    }
                } catch (_) {}
                pollYTBlockStatus(false);
            };
        }
        if (closeBlockBtn) {
            closeBlockBtn.onclick = () => {
                const bar = document.getElementById('yt-block-bar');
                if (bar) bar.classList.add('hidden');
                setYTStatus('');
            };
        }
        if (openBlockBtn) {
            openBlockBtn.onclick = async () => {
                if (!ytStudioState.lastBlockFolder) return;
                await loadFolders();
                const sel = document.getElementById('folder-select');
                if (sel && Array.from(sel.options).some(o => o.value === ytStudioState.lastBlockFolder)) {
                    sel.value = ytStudioState.lastBlockFolder;
                    localStorage.setItem('pixel_dj_folder', ytStudioState.lastBlockFolder);
                    await loadLibrary();
                }
            };
        }
        if (mixBlockBtn) {
            mixBlockBtn.onclick = async () => {
                if (!ytStudioState.lastBlockFolder) return;
                await loadFolders();
                const sel = document.getElementById('folder-select');
                if (sel && Array.from(sel.options).some(o => o.value === ytStudioState.lastBlockFolder)) {
                    sel.value = ytStudioState.lastBlockFolder;
                    localStorage.setItem('pixel_dj_folder', ytStudioState.lastBlockFolder);
                    await loadLibrary();
                    if (autoSession.active && autoSession.sessionId) {
                        switchAutoSessionFolder(ytStudioState.lastBlockFolder);
                    } else {
                        startPixelAutoSession();
                    }
                }
            };
        }
        document.querySelectorAll('.yt-preset-chip').forEach((chip) => {
            chip.onclick = () => {
                const wasBlock = ytStudioState.mode === 'block';
                setYTMode(wasBlock ? 'block' : 'discover');
                if (qInput) qInput.value = chip.dataset.theme || '';
                const bpmEl = document.getElementById('yt-dlp-bpm');
                if (bpmEl) bpmEl.value = chip.dataset.bpm || '';
                ytStudioState.targetCamelot = '';
                if (wasBlock) startYTThemeBlock();
                else runMixDiscoverSearch();
            };
        });
        setYTMode('track');
        pollYTBlockStatus(true);
    }

    // --- DJ Studio Focus Mode Heartbeat (suspends heavy Pixel background agents while Studio DJ is open) ---
    function initDJStudioFocusHeartbeat() {
        const pillEl = document.getElementById('dj-focus-pill');
        const labelEl = document.getElementById('dj-focus-label');
        const sendHeartbeat = async (active) => {
            try {
                const res = await fetch('/api/dj/studio/heartbeat', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({ active: !!active }),
                    keepalive: !active,
                });
                if (res.ok && active) {
                    const st = await res.json();
                    if (pillEl) pillEl.classList.toggle('active', !!st.active);
                    if (labelEl) labelEl.textContent = st.active ? '🔇 Fond Pixel : Pause' : '⚡ Fond Pixel : Actif';
                }
            } catch (_) {}
        };
        sendHeartbeat(true);
        setInterval(() => sendHeartbeat(true), 20000);
        const releaseOnExit = () => {
            try {
                const blob = new Blob([JSON.stringify({ active: false })], { type: 'application/json' });
                navigator.sendBeacon('/api/dj/studio/heartbeat', blob);
            } catch (_) {}
        };
        window.addEventListener('pagehide', releaseOnExit);
        window.addEventListener('beforeunload', releaseOnExit);
    }

    // Init
    syncWideWavesLayout();
    drawWaveform(decks.a);
    drawWaveform(decks.b);
    drawDualScrollingWaveform();
    refreshAudioOutputDevices();
    loadFolders().then(loadLibrary);
    pollFolderAnalyzeStatus();
    initYouTubeStudioSearch();
    initDJStudioFocusHeartbeat();
    initHerculesMK2HID();
    initPioneerFLX4MIDI();
})();
