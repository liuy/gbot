package com.gbot.android.service

import android.app.Notification
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Intent
import android.os.IBinder
import androidx.core.app.NotificationCompat
import com.gbot.android.ArtifactDownloader
import com.gbot.android.GbotProcess
import com.gbot.android.MainActivity
import com.gbot.android.R
import com.gbot.android.server.GbotWebSocketClient
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import kotlinx.coroutines.runInterruptible
import java.net.URI
import java.net.URISyntaxException
import kotlin.math.min

/**
 * ConnectionForegroundService owns the persistent outbound WebSocket to gbot.
 * It dials ws://host:port/ws on start, stays connected for the service
 * lifetime, and reconnects with exponential backoff (1→60s) on any drop. It
 * is a plain started service (2026-12-13 user call: no persistent background
 * need) — no foreground card, the loop runs while the process lives; the
 * actual command/response protocol lives in GbotWebSocketClient.
 *
 * Replaces the old SSH reverse tunnel: the persistence role the tunnel played
 * is now filled by this always-on WS client.
 */
class ConnectionForegroundService : Service() {

    companion object {
        const val DOWNLOAD_NOTIFICATION_ID = 1002
        const val EXTRA_HOST = "extra_host" // gbot server host (was: SSH server host)
        const val EXTRA_PORT = "extra_port" // gbot server port, default 8765
        const val DEFAULT_HOST = "127.0.0.1"
        const val DEFAULT_PORT = 8765

        // Companion-level so the fallback logic stays unit-testable without
        // Robolectric (its native binder does not load on arm64 Termux JVMs).
        internal fun resolveTarget(intent: Intent?): Pair<String, Int> = Pair(
            intent?.getStringExtra(EXTRA_HOST) ?: DEFAULT_HOST,
            intent?.getIntExtra(EXTRA_PORT, DEFAULT_PORT) ?: DEFAULT_PORT,
        )

        /**
         * Events URI for the loop to dial. Origin-form hosts (https://machine.ts.net)
         * carry their own scheme: the event stream rides wss/ws alongside the page,
         * and an authority without its own port takes the entered port (bare hosts
         * keep the legacy ws://host:port form). Trailing slashes are trimmed so an
         * origin saved as "https://host/" cannot grow a "//ws" path. Null when the
         * built URI does not parse — the caller backs off and retries instead of
         * crashing.
         */
        internal fun buildEventsUri(host: String, port: Int): URI? = try {
            // A scheme authority without its own port takes the entered port
            // (userinfo-stripped hostport test) — dropping it dials
            // scheme-default 80/443, where no daemon listens. Mirrors
            // buildTargetUrl and web/ui target_store.ts.
            val scheme = Regex("^(https?://)([^/?#]+)((?:/.*)?)$").find(host)
            when {
                scheme == null -> URI("ws://$host:$port/ws")
                else -> {
                    val hostport = scheme.groupValues[2].substringAfterLast('@')
                    val authority = if (Regex(":\\d*$").containsMatchIn(hostport) || port <= 0) {
                        scheme.groupValues[2]
                    } else {
                        "${scheme.groupValues[2]}:$port"
                    }
                    val wsScheme = if (scheme.groupValues[1] == "https://") "wss" else "ws"
                    URI("$wsScheme://$authority${scheme.groupValues[3].trimEnd('/')}/ws")
                }
            }
        } catch (_: URISyntaxException) {
            null
        }

        // Connection label: bare hosts append the port; a scheme host whose
        // authority lacks its own port dials the entered port (see
        // buildEventsUri), so the label names what is actually dialed; an
        // authority with its own port shows verbatim.
        internal fun targetLabel(host: String, port: Int): String {
            val scheme = Regex("^(https?://)([^/?#]+)((?:/.*)?)$").find(host)
                ?: return "$host:$port"
            val hostport = scheme.groupValues[2].substringAfterLast('@')
            return if (Regex(":\\d*$").containsMatchIn(hostport) || port <= 0) {
                host
            } else {
                "${scheme.groupValues[1]}${scheme.groupValues[2]}:$port"
            }
        }
    }

    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)
    @Volatile private var active = false
    private var loopJob: Job? = null

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onCreate() {
        super.onCreate()
        // The downloader pokes this (throttled) whenever its state changed;
        // rendering stays service-owned: the content is re-synthesized here
        // from the downloader state alone, so two writers can never fight
        // over id 1002.
        ArtifactDownloader.requestRender = { renderDownloadNotification() }
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        val (host, port) = resolveTarget(intent)
        startClient(host, port)
        return START_STICKY
    }

    // internal: the render tests drive the service's real update path.
    internal fun renderDownloadNotification() {
        val notification = buildDownloadNotification(ArtifactDownloader.state.get()) ?: run {
            getSystemService(NotificationManager::class.java).cancel(DOWNLOAD_NOTIFICATION_ID)
            return
        }
        // run() creates the channel before the first state publish, so the
        // render path never finds it missing.
        getSystemService(NotificationManager::class.java)
            .notify(DOWNLOAD_NOTIFICATION_ID, notification)
    }

    // The download card, notify-demo style: title = filename, one detail line
    // "done/total MB", progress bar. Null for every non-Downloading state —
    // the card exists only while bytes are moving.
    internal fun buildDownloadNotification(download: ArtifactDownloader.DownloadState): Notification? {
        val downloading = download as? ArtifactDownloader.DownloadState.Downloading ?: return null
        // The demo contract is MEGABYTES ("62/67 MB"); the bar keeps the raw
        // byte ratio for sub-MB precision.
        val mbDone = downloading.bytesDone / (1024L * 1024L)
        val mbTotal = downloading.bytesTotal / (1024L * 1024L)
        // setProgress takes ints: clamp so artifacts over 2 GB degrade to
        // a saturated bar instead of throwing, and an unknown total (-1)
        // clamps to 0 — the bar then renders indeterminate, not negative.
        val total = downloading.bytesTotal.coerceIn(0, Int.MAX_VALUE.toLong()).toInt()
        val done = downloading.bytesDone.coerceIn(0, Int.MAX_VALUE.toLong()).toInt()
        return NotificationCompat.Builder(this, ArtifactDownloader.PROGRESS_CHANNEL_ID)
            .setSmallIcon(R.drawable.ic_gbot)
            .setContentTitle(downloading.name)
            .setContentText(getString(R.string.download_progress, mbDone, mbTotal))
            .setProgress(total, done, downloading.bytesTotal <= 0)
            .setOngoing(true)
            .setOnlyAlertOnce(true)
            .setContentIntent(
                PendingIntent.getActivity(
                    this,
                    0,
                    Intent(this, MainActivity::class.java),
                    PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
                )
            )
            .build()
    }

    private fun startClient(host: String, port: Int) {
        if (active) return
        active = true
        loopJob = scope.launch { connectLoop(host, port) }
    }

    // connectLoop mirrors SshTunnelManager.connectLoop: dial, on success block
    // until the peer drops, on any failure back off and retry. backoff is
    // 1→2→4→…→60 (cap 60), reset to 1 on a successful connect.
    private suspend fun connectLoop(host: String, port: Int) {
        var backoff = 1
        while (active) {
            var client: GbotWebSocketClient? = null
            try {
                // A full-origin host (https://machine.ts.net) carries its own
                // scheme and port; bare hosts keep ws://host:port.
                val uri = buildEventsUri(host, port)
                    ?: throw IllegalStateException("unparsable target $host")
                // Assign the OUTER client — a local val here shadows it and
                // leaves the finally-block's shutdown() on a perpetual null
                // (leaked socket on every failed dial).
                client = GbotWebSocketClient(
                    uri,
                    // Event lines go straight into the app log buffer — the
                    // old Control tab sink is gone, the WUI panel reads the
                    // buffer directly.
                    onLog = { msg -> GbotProcess.appendEvent(msg) },
                    // Connection changes were a Control-tab status indicator;
                    // the drop is already logged via onLog in onClose.
                    onConnectionChange = { }
                )
                client.setContext(applicationContext)
                // connectBlocking() returns Boolean: true = handshake open,
                // false = connect failed synchronously. The no-arg form is the
                // documented 1.5.6 API; a hung connect is bounded by the OS
                // TCP timeout and the loop eventually retries.
                val opened = client.connectBlocking()
                if (!opened) {
                    GbotProcess.appendEvent("Connect failed at ${targetLabel(host, port)}; retry in ${backoff}s")
                } else if (active) {
                    // Zombie-dial guard: onDestroy may have run during the
                    // handshake — nobody is left to close THIS client, so
                    // never enter awaitClose; the loop tail's !active break
                    // exits and the finally-block reclaims the socket.
                    backoff = 1
                    // runInterruptible: latch.await() is a plain blocking
                    // call — without interruption, cancelling loopJob leaves
                    // the await (and the connection) stuck after onDestroy.
                    runInterruptible { client.awaitClose() }
                }
            } catch (ce: CancellationException) {
                throw ce
            } catch (e: Exception) {
                GbotProcess.appendEvent("Connect failed: ${e.message}; retry in ${backoff}s")
            } finally {
                runCatching { client?.shutdown() }
            }
            if (!active) break
            delay(backoff * 1000L)
            backoff = min(60, backoff * 2)
        }
    }

    override fun onDestroy() {
        // The hook captures this service — dropping it here keeps a destroyed
        // instance from rendering into a later test's or process's shadows.
        ArtifactDownloader.requestRender = null
        // A plain notify() card does not die with the service — cancel it or
        // a mid-download service kill strands the card forever.
        getSystemService(NotificationManager::class.java).cancel(DOWNLOAD_NOTIFICATION_ID)
        active = false
        // No join, no direct shutdown here: connectBlocking() is an
        // uninterruptible block, so join would pin the main thread until the
        // TCP timeout (ANR). The loop side owns reclamation — runInterruptible
        // + finally is the single point — and the cancel signal is what
        // eventually unwinds the coroutine.
        loopJob?.cancel()
        scope.cancel()
        super.onDestroy()
    }
}
