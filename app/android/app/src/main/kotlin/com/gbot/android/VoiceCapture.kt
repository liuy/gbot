package com.gbot.android

import android.Manifest
import android.annotation.SuppressLint
import android.content.Context
import android.content.pm.PackageManager
import android.media.AudioDeviceInfo
import android.media.AudioFormat
import android.media.AudioManager
import android.media.AudioRecord
import android.media.MediaRecorder
import android.os.Build
import androidx.core.content.ContextCompat

// Native mic capture for the APK STT path: AudioRecord (VOICE_RECOGNITION,
// 16k/mono/s16le) replaces the browser getUserMedia chain that http origins
// cannot use. SINK AND LEVEL RUN ON THE CAPTURE THREAD — callers must hop to
// the main thread themselves (JavaScriptReplyProxy is UI-thread-only).
// Diagnostics go through GbotProcess.appendEvent (synchronized logBuffer,
// safe from any thread).
//
// Hardware-facing paths (AudioRecord build / read loop / thread parking /
// SCO link bring-up) are NOT unit-tested: JUnit/Robolectric's AudioRecord
// shadow is a hollow stub that would only test the mock — the device matrix
// covers them, the same boundary ChatFragment's WebView wiring already has.

/** s16le wire format: 512 samples × 2 bytes = 1024 bytes per frame, the
 *  STT_FRAME_SAMPLES contract the JS worklet emits (stt.ts). */
private const val FRAME_SAMPLES = 512

/**
 * Worklet `emit()` contract, byte-for-byte: accumulate samples, emit ONLY
 * full frames, carry the sub-frame tail across pushes, and a stop simply
 * drops the tail (a partial frame is never sent). Each emitted ByteArray is
 * exactly frameSamples × 2 little-endian bytes.
 */
internal class PcmFrameAssembler(private val frameSamples: Int) {
    private val buf = ShortArray(frameSamples)
    private var len = 0

    fun push(samples: ShortArray, count: Int): List<ByteArray> {
        val frames = mutableListOf<ByteArray>()
        var i = 0
        while (i < count) {
            val take = minOf(frameSamples - len, count - i)
            System.arraycopy(samples, i, buf, len, take)
            len += take
            i += take
            if (len == frameSamples) {
                frames.add(encodeFrame())
                len = 0
            }
        }
        return frames
    }

    /** Samples buffered awaiting a full frame — the tail a stop will drop. */
    fun pending(): Int = len

    private fun encodeFrame(): ByteArray {
        val out = ByteArray(frameSamples * 2)
        for (j in 0 until frameSamples) {
            // Kotlin Short is signed: sign-widen then mask each byte out of
            // the 0x10000 wrap floatTo16Le applies to negatives on the JS
            // side — -32767 lands as 0x8001 little-endian, never 0xFFFF.
            val u = buf[j].toInt()
            out[2 * j] = (u and 0xff).toByte()
            out[2 * j + 1] = ((u shr 8) and 0xff).toByte()
        }
        return out
    }
}

/**
 * Aura level (voice page field) from raw PCM: RMS of n/32767 × 3.2 clamped
 * to 1 — the same math as JS rmsOf. The browser reads
 * getByteTimeDomainData (128↔0, ±127↔±1); /32767 is the endpointer codec's
 * normalization instead. Aura is a 10Hz visual signal, the quantization
 * difference is invisible and accepted.
 */
internal fun pcmLevel(samples: ShortArray, count: Int): Float {
    if (count <= 0) return 0f
    var sum = 0.0
    for (i in 0 until count) {
        val v = samples[i] / 32767.0
        sum += v * v
    }
    val rms = Math.sqrt(sum / count)
    return minOf(1f, (rms * 3.2).toFloat())
}

/**
 * Input route, decided at start() and never re-evaluated mid-capture (v1: an
 * unplug drops to system default routing until the next press — accepted).
 * Priority by type, first hit wins: BT SCO > wired headset > builtin mic.
 * Generic over the element type because AudioDeviceInfo cannot be
 * instantiated off-device (hidden constructor): tests feed plain Ints with
 * the identity typeOf, production feeds getDevices(GET_DEVICES_INPUTS) with
 * { it.type }.
 */
internal fun <T> selectInputDevice(devices: Iterable<T>, typeOf: (T) -> Int): T? {
    for (type in intArrayOf(
        AudioDeviceInfo.TYPE_BLUETOOTH_SCO,
        AudioDeviceInfo.TYPE_WIRED_HEADSET,
        AudioDeviceInfo.TYPE_BUILTIN_MIC,
    )) {
        devices.firstOrNull { typeOf(it) == type }?.let { return it }
    }
    return null
}

/**
 * Bounded poll for the SCO link to actually come up: the activation call
 * returns long before the physical link does, and reading the SCO device
 * before it is up yields silence. Clock (sleep) and probe (connected) are
 * injected so tests drive the timeout path without ever really waiting.
 * The check after the last sleep reads the post-budget state, not a repeat.
 */
internal fun awaitScoConnected(
    connected: () -> Boolean,
    sleep: (Long) -> Unit,
    budgetMs: Long,
    stepMs: Long,
): Boolean {
    var waited = 0L
    while (waited < budgetMs) {
        if (connected()) return true
        sleep(stepMs)
        waited += stepMs
    }
    return connected()
}

class VoiceCapture(
    private val appContext: Context,
    private val sink: (ByteArray) -> Unit,
    private val level: (Float) -> Unit,
) {
    private val lock = Any()
    @Volatile private var running = false
    @Volatile private var record: AudioRecord? = null
    @Volatile private var scoRequested = false
    private var thread: Thread? = null

    /**
     * Idempotent start. false (with an appendEvent breadcrumb) when the
     * permission is missing or AudioRecord refuses the route (mic busy, no
     * 16k input) — the JS layer surfaces sttInitFailed. May join a stale
     * capture thread for up to 1s inside the lock; the normal path is 0ms
     * (the thread already exited) and the join only fires in the
     * start-races-exiting-thread corner. With a Bluetooth headset present,
     * additionally waits up to ~1s inside the lock for the SCO link.
     */
    // The RECORD_AUDIO runtime check below precedes every AudioRecord use;
    // lint cannot see across the checkSelfPermission guard.
    @SuppressLint("MissingPermission")
    fun start(): Boolean = synchronized(lock) {
        if (running) return true
        thread?.takeIf { it.isAlive }?.let { stale ->
            try {
                stale.join(1000)
            } catch (_: InterruptedException) {
                Thread.currentThread().interrupt()
            }
        }
        if (ContextCompat.checkSelfPermission(appContext, Manifest.permission.RECORD_AUDIO)
            != PackageManager.PERMISSION_GRANTED
        ) {
            GbotProcess.appendEvent(TAG, "start refused: RECORD_AUDIO not granted")
            return false
        }
        val minBuf = AudioRecord.getMinBufferSize(
            SAMPLE_RATE, AudioFormat.CHANNEL_IN_MONO, AudioFormat.ENCODING_PCM_16BIT,
        )
        if (minBuf <= 0) {
            GbotProcess.appendEvent(TAG, "getMinBufferSize=$minBuf — no 16k mono input route")
            return false
        }
        val rec: AudioRecord = try {
            AudioRecord.Builder()
                // VOICE_RECOGNITION asks the HAL for the raw stream: no AGC /
                // noise suppression / echo cancellation post-processing —
                // the daemon endpointer's energy thresholds want the
                // unprocessed mic signal.
                .setAudioSource(MediaRecorder.AudioSource.VOICE_RECOGNITION)
                .setAudioFormat(
                    AudioFormat.Builder()
                        .setSampleRate(SAMPLE_RATE)
                        .setChannelMask(AudioFormat.CHANNEL_IN_MONO)
                        .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
                        .build()
                )
                // At least 2× the 100ms read block so the driver never
                // starves between reads.
                .setBufferSizeInBytes(maxOf(minBuf, 6400))
                .build()
        } catch (e: Exception) {
            GbotProcess.appendEvent(TAG, "AudioRecord builder failed: ${e.javaClass.simpleName}: ${e.message}")
            return false
        }
        // Route pick at start(): BT SCO > wired > builtin, first type hit
        // in GET_DEVICES_INPUTS. A Bluetooth pick must raise the SCO link
        // first; timeout/refusal is NOT an error — degrade to the next
        // priority and capture anyway. BT flakiness must never block the
        // voice main path: the user re-pressing the mic recovers, a dead
        // dictation button does not.
        val audio = appContext.getSystemService(Context.AUDIO_SERVICE) as AudioManager
        val inputs = audio.getDevices(AudioManager.GET_DEVICES_INPUTS).toList()
        var picked = selectInputDevice(inputs) { it.type }
        if (picked?.type == AudioDeviceInfo.TYPE_BLUETOOTH_SCO && !activateSco(audio)) {
            picked = selectInputDevice(
                inputs.filter { it.type != AudioDeviceInfo.TYPE_BLUETOOTH_SCO },
            ) { it.type }
        }
        // Pin the selected route: without this a connected headset could
        // still steal the route mid-utterance. A refusal only drops the
        // preference — capture continues on the default route.
        if (picked != null && !rec.setPreferredDevice(picked)) {
            GbotProcess.appendEvent(TAG, "setPreferredDevice(type=${picked.type}) refused — default route")
        }
        try {
            rec.startRecording()
        } catch (e: Exception) {
            GbotProcess.appendEvent(TAG, "startRecording threw: ${e.message}")
            runCatching { rec.release() }
            releaseSco()
            return false
        }
        if (rec.recordingState != AudioRecord.RECORDSTATE_RECORDING) {
            // startRecording can "succeed" while another app holds the mic:
            // the state is the truth, not the absence of a throw.
            GbotProcess.appendEvent(TAG, "recordingState=${rec.recordingState} — mic busy?")
            runCatching { rec.release() }
            releaseSco()
            return false
        }
        record = rec
        running = true
        thread = Thread({ runLoop(rec) }, "gbot-voice-capture").apply { start() }
        GbotProcess.appendEvent(TAG, "capture started (16k mono s16le)")
        true
    }

    private fun runLoop(rec: AudioRecord) {
        val assembler = PcmFrameAssembler(FRAME_SAMPLES)
        val samples = ShortArray(READ_SAMPLES)
        try {
            while (running) {
                val n = rec.read(samples, 0, READ_SAMPLES)
                if (n <= 0) {
                    GbotProcess.appendEvent(TAG, "read returned $n — capture ended")
                    break
                }
                for (frame in assembler.push(samples, n)) sink(frame)
                level(pcmLevel(samples, n))
            }
        } finally {
            synchronized(lock) {
                runCatching { rec.stop() }
                runCatching { rec.release() }
                // Identity guard: a start() that already replaced this
                // capture owns `running`/`record` now — this unwind must not
                // clear the newcomer's state out from under it.
                if (record === rec) {
                    record = null
                    running = false
                    releaseSco()
                }
            }
        }
    }

    /**
     * Bring the SCO link up for the BT headset the caller has selected,
     * layered by API: 31+ setCommunicationDevice (the modern path — starts
     * SCO on its own, and takes a SINK device only: the matching source/mic
     * is picked by the platform, per the AudioDeviceInfo contract); 28-30
     * startBluetoothSco + setBluetoothScoOn (deprecated at 31, but the only
     * lever in that range). Then a bounded ~1s wait for the physical link —
     * the per-tier completion signals are getCommunicationDevice flipping to
     * the BT SCO device (routing applied, per the official self-managed call
     * guide) and isBluetoothScoOn. A timeout is not an error: it releases the
     * request and the caller degrades — see start(). Runs on the caller's
     * thread inside the start() lock (worst case ~1s on the JavaBridge
     * thread, Bluetooth-headset case only).
     */
    private fun activateSco(audio: AudioManager): Boolean {
        val sink: AudioDeviceInfo? = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
            audio.availableCommunicationDevices
                .firstOrNull { it.type == AudioDeviceInfo.TYPE_BLUETOOTH_SCO }
        } else {
            null
        }
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
            if (sink == null || !audio.setCommunicationDevice(sink)) {
                GbotProcess.appendEvent(TAG, "sco communication device refused — fallback route")
                return false
            }
            scoRequested = true
        } else {
            @Suppress("DEPRECATION")
            audio.startBluetoothSco()
            @Suppress("DEPRECATION")
            audio.setBluetoothScoOn(true)
            scoRequested = true
        }
        val linked = try {
            awaitScoConnected(
                connected = {
                    if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
                        audio.getCommunicationDevice()?.type == AudioDeviceInfo.TYPE_BLUETOOTH_SCO
                    } else {
                        @Suppress("DEPRECATION")
                        audio.isBluetoothScoOn()
                    }
                },
                sleep = { Thread.sleep(it) },
                budgetMs = SCO_WAIT_BUDGET_MS,
                stepMs = SCO_WAIT_STEP_MS,
            )
        } catch (_: InterruptedException) {
            Thread.currentThread().interrupt()
            false
        }
        if (!linked) {
            releaseSco()
            GbotProcess.appendEvent(TAG, "sco wait timeout — fallback route")
        }
        return linked
    }

    /**
     * Undo the SCO request. Not optional hygiene: the communication-device /
     * SCO request lives as long as the process (AudioManager docs), and left
     * set it would keep routing the app's own audio — TTS playback included
     * — through the SCO telephony band instead of A2DP.
     */
    private fun releaseSco() {
        if (!scoRequested) return
        scoRequested = false
        // A crashed audioserver makes these AudioManager calls throw
        // rethrowFromSystemServer on a background thread — an uncaught
        // RuntimeException there kills the process. Capture teardown must
        // never be the thing that crashes the app.
        runCatching {
            val audio = appContext.getSystemService(Context.AUDIO_SERVICE) as AudioManager
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
                audio.clearCommunicationDevice()
            } else {
                @Suppress("DEPRECATION")
                audio.stopBluetoothSco()
                @Suppress("DEPRECATION")
                audio.setBluetoothScoOn(false)
            }
        }
    }

    /**
     * Idempotent stop. record.stop() unblocks the pending blocking read so
     * the capture thread exits through its own release path; the join runs
     * OUTSIDE the lock because that release path needs the lock to finish —
     * joining under it would deadlock the 500ms away every time.
     */
    fun stop() {
        running = false
        val t: Thread?
        synchronized(lock) {
            record?.let { runCatching { it.stop() } }
            t = thread
        }
        t?.let {
            try {
                it.join(500)
            } catch (_: InterruptedException) {
                Thread.currentThread().interrupt()
            }
        }
        thread = null
    }

    private companion object {
        const val TAG = "voice"
        const val SAMPLE_RATE = 16000
        // One 100ms read block: 1600 samples; the assembler slices full
        // 512-sample frames out of it, and level() fires ~10Hz.
        const val READ_SAMPLES = 1600
        // SCO link bring-up budget: HFP connects within a few hundred ms,
        // one second covers the jitter; 100ms steps keep the wait bounded
        // without pegging the binder.
        const val SCO_WAIT_BUDGET_MS = 1000L
        const val SCO_WAIT_STEP_MS = 100L
    }
}
