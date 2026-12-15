package com.gbot.android

import android.Manifest
import android.app.Activity
import android.content.Context
import android.content.Intent
import android.content.ActivityNotFoundException
import android.content.pm.PackageManager
import android.content.res.ColorStateList
import android.content.res.Configuration
import android.graphics.Bitmap
import android.graphics.drawable.Drawable
import android.graphics.drawable.GradientDrawable
import android.graphics.drawable.RippleDrawable
import android.graphics.drawable.ShapeDrawable
import android.graphics.drawable.shapes.RoundRectShape
import android.net.Uri
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.util.Log
import android.view.LayoutInflater
import android.view.View
import android.view.ViewGroup
import android.view.animation.AlphaAnimation
import android.view.animation.Animation
import android.webkit.JavascriptInterface
import android.webkit.PermissionRequest
import android.webkit.ValueCallback
import android.webkit.WebChromeClient
import android.webkit.WebResourceError
import android.webkit.WebResourceRequest
import android.webkit.WebView
import android.webkit.WebViewClient
import android.widget.FrameLayout
import android.widget.LinearLayout
import android.widget.ProgressBar
import android.widget.TextView
import android.widget.Toast
import androidx.activity.result.ActivityResultLauncher
import androidx.activity.result.contract.ActivityResultContracts
import androidx.appcompat.app.AppCompatDelegate
import androidx.browser.customtabs.CustomTabColorSchemeParams
import androidx.browser.customtabs.CustomTabsIntent
import androidx.core.content.ContextCompat
import androidx.core.content.FileProvider
import androidx.core.view.WindowInsetsControllerCompat
import androidx.core.view.doOnLayout
import androidx.fragment.app.Fragment
import androidx.webkit.JavaScriptReplyProxy
import androidx.webkit.WebMessageCompat
import androidx.webkit.WebSettingsCompat
import androidx.webkit.WebViewCompat
import androidx.webkit.WebViewFeature
import com.google.gson.Gson
import com.google.gson.JsonArray
import com.google.gson.JsonObject
import com.google.gson.JsonParser
import com.google.gson.JsonPrimitive
import java.io.File
import java.util.Locale

class ChatFragment : Fragment() {

    /** One user-configured remote daemon endpoint. NAME is the identity. */
    data class RemoteTarget(val name: String, val host: String, val port: Int)

    // Splash endpoint picker types — class-level like RemoteTarget (classifiers
    // nested in a companion object are not reachable as Outer.Name), so the
    // plain-JUnit tests can reference them JVM-only, no Robolectric.

    /** Connection phase the splash is in; drives the active pill's state. */
    enum class SplashPhase { CONNECTING, LIVE, FAILED }

    /** Visual state of one pill. */
    enum class SplashPillState { IDLE, CONNECTING, ACTIVE, FAILED }

    /** Rendered descriptor of one splash pill. key: TARGET_LOCAL or the remote NAME. */
    data class SplashPill(
        val key: String,
        val isLocal: Boolean,
        val name: String,
        val address: String,
    )

    companion object {
        private const val TAG = "ChatFragment"

        // Persist across Fragment recreation — the system may destroy the
        // Fragment while the file picker / camera is open, and the recreated
        // Fragment needs the original callback and camera URI to deliver the
        // result to WebView.
        @Volatile
        private var pendingFileCallback: ValueCallback<Array<Uri>>? = null
        @Volatile
        private var cameraPhotoUri: Uri? = null

        // WUI target switch prefs — the single source of truth for pointing
        // the WebView at the LOCAL daemon or one of several user-configured
        // REMOTE ones. The WUI reads/writes them only through the GBotNative
        // bridge. KEY_REMOTES holds a JSON array of named endpoints (name is
        // the identity); KEY_CURRENT names the active endpoint when the
        // target is remote.
        private const val PREFS_FILE = "wui"
        const val KEY_TARGET = "wui_target" // "local" | "remote", default local
        const val KEY_REMOTES = "wui_remotes" // JSON array [{"name","host","port"}, ...]
        const val KEY_CURRENT = "wui_current" // remote NAME when target == remote
        // Legacy single-remote keys — consumed once by migrateLegacyRemote,
        // then removed. No code writes them anymore.
        private const val KEY_REMOTE_NAME = "wui_remote_name"
        private const val KEY_REMOTE_HOST = "wui_remote_host"
        private const val KEY_REMOTE_PORT = "wui_remote_port"
        const val TARGET_LOCAL = "local"
        const val TARGET_REMOTE = "remote"
        private const val LOCAL_URL = "http://127.0.0.1:8765/"
        private const val DEFAULT_REMOTE_PORT = 8765

        // Rejection reasons surfaced as Kotlin toasts (the page pre-validates
        // with its own i18n'd copies; these are the backstop).
        internal const val MSG_NAME_REQUIRED = "名称不能为空"
        internal const val MSG_NAME_DUPLICATE = "名称不能重复"
        internal const val MSG_HOST_INVALID = "远程主机格式无效（仅主机名，端口单独填写）"
        internal const val MSG_PORT_INVALID = "端口必须是 1-65535"

        // Companion-level so the endpoint-list math stays unit-testable
        // without Robolectric (its native binder does not load on arm64
        // Termux JVMs), like buildTargetUrl above. Gson does the JSON work —
        // org.json is stubbed (throws) in local unit tests.

        /**
         * Parse the stored/passed JSON array of {"name","host","port"}.
         * ANY malformation (non-JSON, non-array, non-object element) degrades
         * to an empty list — never throws. Missing fields parse to values
         * that fail validation ("", 0).
         */
        internal fun parseRemoteTargets(json: String?): List<RemoteTarget> {
            if (json.isNullOrBlank()) return emptyList()
            return try {
                val element = JsonParser.parseString(json)
                if (!element.isJsonArray) return emptyList()
                val targets = mutableListOf<RemoteTarget>()
                for (el in element.asJsonArray) {
                    if (!el.isJsonObject) return emptyList()
                    val obj = el.asJsonObject
                    val name = (obj.get("name") as? JsonPrimitive)?.asString ?: ""
                    val host = (obj.get("host") as? JsonPrimitive)?.asString ?: ""
                    val port = try {
                        (obj.get("port") as? JsonPrimitive)?.asInt ?: 0
                    } catch (e: NumberFormatException) {
                        0
                    }
                    targets.add(RemoteTarget(name, host, port))
                }
                targets
            } catch (e: Exception) {
                emptyList()
            }
        }

        /** Serialize entries to the canonical stored JSON array shape. */
        internal fun serializeRemoteTargets(targets: List<RemoteTarget>): String {
            val array = JsonArray()
            for (t in targets) {
                val obj = JsonObject()
                obj.addProperty("name", t.name)
                obj.addProperty("host", t.host)
                obj.addProperty("port", t.port)
                array.add(obj)
            }
            return array.toString()
        }

        /**
         * Validate EVERY entry (after edge-trimming): name non-empty and
         * unique, host non-blank with no whitespace, '/' or ':', port
         * 1-65535. Returns null when the whole list is valid, else the toast
         * message for the first offending entry. An empty list is valid —
         * clearing all remotes is a legitimate save.
         */
        internal fun validateRemoteTargets(targets: List<RemoteTarget>): String? {
            val seen = HashSet<String>()
            for (t in targets) {
                val name = t.name.trim()
                val host = t.host.trim()
                if (name.isEmpty()) return MSG_NAME_REQUIRED
                if (host.isEmpty() || host.any { it.isWhitespace() }) return MSG_HOST_INVALID
                // The colon/slash ban is for bare hostnames (port lives in its
                // own field). A full-origin host (https://machine.ts.net)
                // carries scheme and port inside the string — getUserMedia
                // needs it for the secure context.
                if (!host.startsWith("https://") && !host.startsWith("http://") &&
                    ('/' in host || ':' in host)
                ) return MSG_HOST_INVALID
                if (t.port !in 1..65535) return MSG_PORT_INVALID
                if (!seen.add(name)) return MSG_NAME_DUPLICATE
            }
            return null
        }

        /**
         * Legacy single-entry migration: the old prefs held one optional
         * name + host + port. A blank host means nothing was configured →
         * null; a blank display name falls back to the host so the entry
         * still satisfies the "name non-empty" identity rule.
         */
        internal fun legacyRemoteTarget(name: String, host: String, port: Int): RemoteTarget? {
            val trimmedHost = host.trim()
            if (trimmedHost.isEmpty()) return null
            return RemoteTarget(name.trim().ifEmpty { trimmedHost }, trimmedHost, port)
        }

        /**
         * Post-save reconciliation of the target pref: a save that removed
         * or renamed the endpoint named by wui_current would strand the next
         * launch on a name that matches nothing (currentRemote() → null →
         * silently local URL). Returns TARGET_LOCAL when the active remote
         * no longer exists, null when the prefs need no change.
         */
        internal fun reconcileTargetAfterSave(
            target: String,
            current: String,
            saved: List<RemoteTarget>,
        ): String? =
            if (target == TARGET_REMOTE && saved.none { it.name == current }) TARGET_LOCAL else null

        // Splash endpoint picker — pure decision logic, companion-level like
        // the functions above so it stays unit-testable without Robolectric
        // (its native binder does not load on arm64 Termux JVMs). Localized
        // labels are passed IN as plain strings: no resource lookup here.

        /**
         * Local pill first, then remotes in stored order; an empty remote
         * list yields an empty list — no group renders and the wordmark
         * stays dead-center. Remote pill address is "host:port"; the local
         * pill's address is localAddress verbatim (it is a localized label,
         * not an endpoint).
         */
        internal fun splashPillSpecs(
            remotes: List<RemoteTarget>,
            localName: String,
            localAddress: String,
        ): List<SplashPill> =
            if (remotes.isEmpty()) {
                emptyList()
            } else {
                listOf(SplashPill(TARGET_LOCAL, true, localName, localAddress)) +
                    remotes.map { SplashPill(it.name, false, it.name, "${it.host}:${it.port}") }
            }

        /**
         * Which visual state a pill is in, given the active target + phase:
         * the active key is TARGET_LOCAL when target is local, else the
         * stored current remote NAME. A stale currentName matching no pill
         * selects nothing (every pill IDLE) — mirrors buildTargetUrl's
         * degrade-to-local behavior.
         */
        internal fun splashPillState(
            pillKey: String,
            target: String,
            currentName: String,
            phase: SplashPhase,
        ): SplashPillState {
            val activeKey = if (target == TARGET_LOCAL) TARGET_LOCAL else currentName
            if (pillKey != activeKey) return SplashPillState.IDLE
            return when (phase) {
                SplashPhase.CONNECTING -> SplashPillState.CONNECTING
                SplashPhase.LIVE -> SplashPillState.ACTIVE
                SplashPhase.FAILED -> SplashPillState.FAILED
            }
        }

        // Companion-level so the URL math stays unit-testable without
        // Robolectric (its native binder does not load on arm64 Termux JVMs),
        // like ConnectionForegroundService.resolveTarget. An unparsable
        // remote config (blank host) degrades to the local daemon rather
        // than a malformed URL.
        internal fun buildTargetUrl(target: String, host: String, port: Int): String {
            if (target != TARGET_REMOTE || host.isBlank()) return LOCAL_URL
            // Full-origin hosts carry their own scheme: getUserMedia (mic)
            // requires a secure context, so tailscale-serve entries are
            // entered as https://machine.ts.net. Bare hosts keep the legacy
            // http://host:port form (insecure: no mic, everything else
            // works). The port field and a scheme host describe ONE origin:
            // an authority without its own port takes the entered port —
            // dropping it points the switch at scheme-default 80/443, where
            // no daemon listens. "Own port" is tested on the
            // userinfo-stripped hostport: [::1]'s colons and user:pass@'s
            // are not port separators. Mirrors web/ui target_store.ts.
            val scheme = Regex("^(https?://)([^/?#]+)((?:/.*)?)$").find(host)
                ?: return "http://$host:$port/"
            val hostport = scheme.groupValues[2].substringAfterLast('@')
            val authority = if (Regex(":\\d*$").containsMatchIn(hostport) || port <= 0) {
                scheme.groupValues[2]
            } else {
                "${scheme.groupValues[2]}:$port"
            }
            return (scheme.groupValues[1] + authority + scheme.groupValues[3]).trimEnd('/') + "/"
        }
        // Unlike the helpers above this one goes through android.net.Uri, which
        // is stubbed (throws) in plain JUnit — its test runs on Robolectric.
        /**
         * Destination file name for a download URL. lastPathSegment is
         * query-free and already percent-decoded (substringAfterLast('/') kept
         * both the "?v=2" and the raw %20) — that decoding is a caller contract:
         * arbitrary URLs must not be fed here, the artifactURL caller is safe
         * because it encodes each path segment. ':' is stripped because a
         * colon is poison in a real file name / MediaStore DISPLAY_NAME.
         */
        internal fun downloadFileName(url: String): String {
            val segment = Uri.parse(url).lastPathSegment ?: ""
            return segment.replace(":", "").ifBlank { "gbot-download" }
        }

        // ── native STT (voice capture) ──────────────────────────────────
        // Same companion-level treatment as the helpers above: pure string
        // math stays plain-JUnit-testable without a Fragment instance.

        /** window.GBotVoice — sync control bridge (addJavascriptInterface). */
        internal const val VOICE_BRIDGE_NAME = "GBotVoice"

        /** window.GBotVoicePort — WebMessageListener frame channel. Both
         *  bridges register together under one feature gate, so JS seeing
         *  one without the other is impossible. */
        internal const val VOICE_PORT_NAME = "GBotVoicePort"

        /**
         * Guarded injection of the mic-permission answer, the same pattern
         * as __gbotApplySystemTheme/__gbotApplyTarget: a page that never
         * registered the callback (or a navigation that killed it) turns
         * the evaluateJavascript into a no-op instead of a crash.
         */
        internal fun voicePermissionScript(granted: Boolean): String =
            "window.__gbotVoicePermissionResult && window.__gbotVoicePermissionResult($granted);"

        /**
         * %f is the ONLY format verb affected by locale — a comma-locale
         * "0,5000" is invalid JSON that JS silently drops and the aura
         * freezes; Locale.US pins the decimal point.
         */
        internal fun levelJson(v: Float): String =
            String.format(Locale.US, "{\"type\":\"level\",\"v\":%.4f}", v)
    }

    private var webView: WebView? = null
    // Last theme the WUI reported (GBotNative.onThemeChanged); dark is the
    // app's primary look so it doubles as the pre-report default.
    @Volatile private var isDarkTheme: Boolean = true
    private var loadingOverlay: View? = null
    private var splashMark: android.widget.TextView? = null
    // Splash endpoint pills — the escape hatch generalized: a Local pill plus
    // one pill per configured remote, rendered only while the overlay shows.
    // splashPhase tracks the connection so the active pill can show
    // spinner → static dot (accent) / red border on failure.
    private var splashPills: LinearLayout? = null
    private var splashTapHint: TextView? = null
    private var splashPhase = SplashPhase.CONNECTING
    private var lastLoadFailed = false
    private var loadAttempts = 0
    private val handler = Handler(Looper.getMainLooper())

    // Partial Custom Tabs REQUIRE launching via startActivityForResult (or a
    // CustomTabsSession) — a plain startActivity makes Chrome ignore the
    // height extra and open full-screen.
    private val customTabLauncher: ActivityResultLauncher<Intent> =
        registerForActivityResult(ActivityResultContracts.StartActivityForResult()) { }

    // registerForActivityResult must be called during Fragment initialization
    // (as a field initializer), NOT inside a method. This ensures the callback
    // survives Fragment recreation when the system kills it during file picker.
    private val filePickerLauncher: ActivityResultLauncher<Intent> =
        registerForActivityResult(ActivityResultContracts.StartActivityForResult()) { result ->
            val callback = pendingFileCallback
            pendingFileCallback = null
            val data = result.data

            val results: Array<Uri>? = if (result.resultCode == Activity.RESULT_OK) {
                val uris = mutableListOf<Uri>()
                data?.data?.let { uris.add(it) }
                data?.clipData?.let { clip ->
                    for (i in 0 until clip.itemCount) {
                        uris.add(clip.getItemAt(i).uri)
                    }
                }
                if (uris.isNotEmpty()) uris.toTypedArray() else null
            } else {
                null
            }
            callback?.onReceiveValue(results)
        }

    private val cameraLauncher: ActivityResultLauncher<Intent> =
        registerForActivityResult(ActivityResultContracts.StartActivityForResult()) { result ->
            val callback = pendingFileCallback
            pendingFileCallback = null
            val uri = cameraPhotoUri
            cameraPhotoUri = null
            // ACTION_IMAGE_CAPTURE without EXTRA_OUTPUT returns a thumbnail
            // Bitmap in data.extras, not a URI. We provide EXTRA_OUTPUT so the
            // camera writes a full-res JPEG to our FileProvider URI.
            callback?.onReceiveValue(
                if (result.resultCode == Activity.RESULT_OK && uri != null) arrayOf(uri) else null
            )
        }

    // getUserMedia({audio}) is a three-layer grant on Android: manifest
    // declaration, runtime permission, then the WebView's chrome client
    // handing the capture resource to the page. The launcher bridges the
    // async runtime prompt back to the suspended onPermissionRequest.
    private var pendingMicRequest: PermissionRequest? = null
    private val micPermissionLauncher: ActivityResultLauncher<String> =
        registerForActivityResult(ActivityResultContracts.RequestPermission()) { granted ->
            val request = pendingMicRequest
            pendingMicRequest = null
            if (request != null) {
                if (granted) request.grant(request.resources) else request.deny()
            }
        }

    // Native STT permission leg — deliberately separate from
    // micPermissionLauncher above: that one belongs to the WebView's
    // onPermissionRequest (getUserMedia), which the native path never
    // triggers; conflating them would let one consumer steal the other's
    // pending request. registerForActivityResult must stay a field
    // initializer (same contract as filePickerLauncher).
    private val voicePermissionLauncher: ActivityResultLauncher<String> =
        registerForActivityResult(ActivityResultContracts.RequestPermission()) { granted ->
            webView?.evaluateJavascript(voicePermissionScript(granted), null)
        }

    // Native voice-capture state. voiceReplyProxy is handed to us by the
    // WebMessageListener on "init" and dropped on every navigation; the
    // capture feed posts through the CURRENT proxy (a dead page's proxy
    // makes Chromium silently drop the frame — no crash).
    private val voiceLock = Any()
    @Volatile private var voiceReplyProxy: JavaScriptReplyProxy? = null
    @Volatile private var voiceCapture: VoiceCapture? = null

    override fun onCreateView(
        inflater: LayoutInflater,
        container: ViewGroup?,
        savedInstanceState: Bundle?
    ): View {
        val view = inflater.inflate(R.layout.fragment_chat, container, false)
        webView = view.findViewById(R.id.webView)
        loadingOverlay = view.findViewById(R.id.loadingOverlay)
        splashMark = view.findViewById(R.id.splashMark)
        splashPills = view.findViewById(R.id.splashPills)
        splashTapHint = view.findViewById(R.id.splashTapHint)
        startBreathing()
        return view
    }

    override fun onViewCreated(view: View, savedInstanceState: Bundle?) {
        super.onViewCreated(view, savedInstanceState)
        webView?.overScrollMode = View.OVER_SCROLL_NEVER
        webView?.settings?.apply {
            javaScriptEnabled = true
            domStorageEnabled = true
            allowFileAccess = false
        }
        // On-device WebView darkening comes from force dark plus the page's
        // prefers-color-scheme following the app uiMode flip that the
        // applyWuiTheme report path does below — that is what takes the Open
        // Connector console iframe (which only reads prefers-color-scheme)
        // dark once the wui reports a dark theme. setAlgorithmicDarkeningAllowed
        // itself is inert on current devices: Chromium gates it on
        // targetSdk >= 33 and this app targets 28 — kept wired so a future
        // targetSdk bump picks it up. Must be set before the first load.
        if (WebViewFeature.isFeatureSupported(WebViewFeature.ALGORITHMIC_DARKENING)) {
            try {
                webView?.settings?.let { WebSettingsCompat.setAlgorithmicDarkeningAllowed(it, true) }
            } catch (e: UnsupportedOperationException) {
                // isFeatureSupported only counts framework support (API 33+,
                // so it passes under Robolectric too); the setter itself
                // demands WebView-glue support and throws when the glue (an
                // outdated WebView APK, or Robolectric's WebView) doesn't
                // report it. A WebView refusing the call can't darken anyway
                // — degrade to the plain look; logged so stale-WebView
                // devices are diagnosable.
                Log.w(TAG, "setAlgorithmicDarkeningAllowed rejected: ${e.message}")
            }
        }
        // The darkening that actually functions at targetSdk 28 is the legacy
        // force-dark below (applyWebDark): seed it from the current theme
        // state so the initial render is already correct even before the
        // first wui report arrives.
        webView?.let { applyWebDark(it, isDarkTheme) }
        // Web→native theme bridge: the WUI reports its effective theme so the
        // status-bar icon color matches the header background (WUI is the
        // source of truth — it may differ from the system theme). Must be
        // registered before the first loadUrl. Exposes exactly one primitive
        // method on trusted localhost-only content (minSdk 28, so the
        // pre-API-17 reflection hole does not apply).
        webView?.addJavascriptInterface(NativeThemeBridge(), "GBotNative")
        // Read-only app-log bridge for the settings page's app-log panel
        // (same localhost-only trust scope as the theme bridge above).
        webView?.addJavascriptInterface(AppLogsBridge(), AppLogsBridge.BRIDGE_NAME)
        // Long-press message share bridge (same trust scope as above).
        webView?.addJavascriptInterface(ShareBridge(), SHARE_BRIDGE_NAME)
        // Without a listener the WebView silently drops every download —
        // iframe navigations and Content-Disposition responses land in a void.
        // The in-process downloader starts reading on the user's confirm and
        // rides the app's own network stack, so it shares the same VPN/tailscale
        // routing the daemon is reachable through (the system DownloadManager
        // is a separate process whose JobScheduler queue stalls on-device).
        webView?.setDownloadListener { url, _, _, mimeType, _ -> onWebViewDownload(url, mimeType) }
        webView?.webChromeClient = object : WebChromeClient() {
            override fun onPermissionRequest(request: PermissionRequest) {
                // Capture the app context on the binder thread: the posted
                // runnable must not depend on fragment attachment
                // (requireContext() throws once detached — see the
                // NativeThemeBridge note further down this file).
                val app = context?.applicationContext ?: return
                // WebView callbacks arrive on a binder thread — grant/deny
                // must run on the fragment's UI thread.
                activity?.runOnUiThread {
                    // Only a pure audio request is granted: a mixed
                    // [video, audio] payload would hand out VIDEO_CAPTURE
                    // with no CAMERA check ever having run.
                    val audioOnly = request.resources.contains(PermissionRequest.RESOURCE_AUDIO_CAPTURE) &&
                        request.resources.size == 1
                    if (!audioOnly) {
                        request.deny()
                        return@runOnUiThread
                    }
                    if (ContextCompat.checkSelfPermission(app, Manifest.permission.RECORD_AUDIO)
                        == PackageManager.PERMISSION_GRANTED
                    ) {
                        request.grant(request.resources)
                    } else {
                        // Suspends the request while the system prompt runs;
                        // the launcher callback grants or denies on answer.
                        // pendingMicRequest is deliberately NOT persisted
                        // across fragment recreation — the request belongs
                        // to a WebView that dies with the view, and the
                        // reloaded page simply re-asks.
                        pendingMicRequest = request
                        micPermissionLauncher.launch(Manifest.permission.RECORD_AUDIO)
                    }
                }
            }

            override fun onShowFileChooser(
                webView: WebView?,
                filePathCallback: ValueCallback<Array<Uri>>?,
                fileChooserParams: FileChooserParams?
            ): Boolean {
                pendingFileCallback?.onReceiveValue(null)
                pendingFileCallback = filePathCallback

                if (fileChooserParams?.isCaptureEnabled == true) {
                    // Create a temp file for the full-res photo and pass its
                    // URI via EXTRA_OUTPUT. Without this, the camera only
                    // returns a thumbnail Bitmap in data.extras — no URI.
                    val photoFile = File(context!!.cacheDir, "capture_${System.currentTimeMillis()}.jpg")
                    cameraPhotoUri = FileProvider.getUriForFile(
                        context!!, "${context!!.packageName}.fileprovider", photoFile
                    )
                    val intent = Intent(android.provider.MediaStore.ACTION_IMAGE_CAPTURE).apply {
                        putExtra(android.provider.MediaStore.EXTRA_OUTPUT, cameraPhotoUri)
                        addFlags(Intent.FLAG_GRANT_WRITE_URI_PERMISSION)
                    }
                    try {
                        cameraLauncher.launch(intent)
                    } catch (e: Exception) {
                        pendingFileCallback = null
                        return false
                    }
                    return true
                }
                val intent = fileChooserParams?.createIntent() ?: return false
                val acceptTypes = fileChooserParams?.acceptTypes
                if (acceptTypes?.any { it.startsWith(".") } == true) {
                    intent.type = "*/*"
                }
                try {
                    filePickerLauncher.launch(intent)
                } catch (e: Exception) {
                    pendingFileCallback = null
                    return false
                }
                return true
            }
        }

        webView?.webViewClient = object : WebViewClient() {
            override fun shouldOverrideUrlLoading(view: WebView?, request: WebResourceRequest?): Boolean {
                val url = request?.url ?: return false
                val scheme = url.scheme?.lowercase()
                if (scheme == "http" || scheme == "https") {
                    val host = url.host?.lowercase()
                    val port = if (url.port in 0..65535) url.port else if (scheme == "https") 443 else 80
                    // Own origin only (the WebView hosts JS bridges) — a chat
                    // link to any other localhost port must not stay in-app.
                    if ((host == "localhost" || host == "127.0.0.1" || host == "::1") && port == 8765) {
                        return false
                    }
                    // Same-origin navigations stay in the WebView too: the
                    // active remote endpoint is loaded here by loadUrl, and
                    // its JS reload (asset auto-refresh) or in-page links are
                    // app surface, not external links. Without this the
                    // reload bounced into a bottom-sheet Custom Tab.
                    if (sameOrigin(view?.url, url)) {
                        return false
                    }
                    // External http(s): partial bottom-sheet custom tab at
                    // half screen height (adjustable). Chrome builds without
                    // partial-tab support ignore the height extras and fall
                    // back to a full-screen tab.
                    openCustomTab(url)
                    return true
                }
                // mailto:, tel:, intent:, ... → hand to the system.
                return try {
                    startActivity(Intent(Intent.ACTION_VIEW, url))
                    true
                } catch (e: ActivityNotFoundException) {
                    true // nothing can open it — swallow so the WebView doesn't navigate
                }
            }

            override fun onPageFinished(view: WebView?, url: String?) {
                // onPageFinished ALSO fires for the system error page after
                // a failed load — only lift the splash on a real page.
                if (!lastLoadFailed) {
                    splashPhase = SplashPhase.LIVE // no render — overlay is going GONE
                    splashMark?.clearAnimation()
                    loadingOverlay?.visibility = View.GONE
                } else {
                    lastLoadFailed = false // consumed; next attempt starts clean
                }
                // Android WebView's matchMedia('(prefers-color-scheme: light)')
                // initial value is unreliable — inject the real system theme
                // once the page is ready so resolveTheme('system') gets
                // corrected if it guessed wrong.
                applySystemTheme(view)
                // Same injection pattern: push the current target + remote
                // name so the header wordmark renders the active target.
                applyTarget(view)
            }

            override fun onReceivedError(view: WebView?, request: WebResourceRequest?, error: WebResourceError?) {
                if (request?.isForMainFrame() == true) {
                    lastLoadFailed = true // the following onPageFinished is the error page's
                    retryLoad()
                }
            }

            // Every navigation kills the old page's port consumer and its
            // capture before the new page boots — the fresh page re-inits
            // and the listener's own stopVoiceCapture is the second belt.
            override fun onPageStarted(view: WebView?, url: String?, favicon: Bitmap?) {
                stopVoiceCapture()
                voiceReplyProxy = null
            }
        }

        // Native STT bridges, gated as a PAIR: without ArrayBuffer support
        // the port cannot carry binary PCM, so GBotVoice stays unregistered
        // too — the JS side then sees no bridges and takes the browser
        // path (old WebView APKs degrade gracefully). Registered after the
        // webViewClient (the listener's init handler calls
        // stopVoiceCapture) and before tryLoad (the first load's page must
        // already see both globals — javadoc: available when the page
        // begins to load). Origin rule "*" matches the trust surface of
        // the three addJavascriptInterface bridges above, which already
        // inject into arbitrary pages.
        if (WebViewFeature.isFeatureSupported(WebViewFeature.WEB_MESSAGE_LISTENER) &&
            WebViewFeature.isFeatureSupported(WebViewFeature.WEB_MESSAGE_ARRAY_BUFFER)
        ) {
            webView?.addJavascriptInterface(GBotVoiceBridge(), VOICE_BRIDGE_NAME)
            webView?.let { wv ->
                WebViewCompat.addWebMessageListener(
                    wv, VOICE_PORT_NAME, setOf("*"),
                    object : WebViewCompat.WebMessageListener {
                        override fun onPostMessage(
                            view: WebView,
                            message: WebMessageCompat,
                            sourceOrigin: Uri,
                            isMainFrame: Boolean,
                            replyProxy: JavaScriptReplyProxy,
                        ) {
                            // iframe noise is ignored: only the main frame
                            // owns the capture lifecycle.
                            if (!isMainFrame) return
                            if (message.type == WebMessageCompat.TYPE_STRING && message.data == "init") {
                                stopVoiceCapture() // new page: the old capture's consumer is dead
                                voiceReplyProxy = replyProxy
                                GbotProcess.appendEvent("voice", "port ready (main frame)")
                                replyProxy.postMessage("""{"type":"ready"}""")
                            }
                        }
                    },
                )
            }
        } else {
            GbotProcess.appendEvent("voice", "web message listener unsupported — native STT disabled")
        }

        tryLoad()
        updateStatusBarIcons()
    }

    // No storage permission on any API level: MediaStore Downloads on 29+,
    // the app-scoped external dir on 28. Failures surface as a notification
    // plus an event-log line — never a silent drop like the old enqueue did.
    internal fun onWebViewDownload(url: String, mimeType: String?) {
        val ctx = context ?: return
        ArtifactDownloader.start(ctx, url, downloadFileName(url), mimeType)
    }

    private fun retryLoad() {
        if (loadAttempts < 10) {
            loadAttempts++
            handler.postDelayed({ tryLoad() }, 1000)
        } else {
            // Daemon never came up: wordless failure state — the wordmark
            // stops breathing, dims and flickers in the danger red; the
            // whole overlay becomes tap-to-retry.
            splashPhase = SplashPhase.FAILED
            renderSplashPills()
            setFailureStyle()
            splashMark?.announceForAccessibility(getString(R.string.splash_failure_announcement))
            splashTapHint?.visibility = View.VISIBLE
            loadingOverlay?.setOnClickListener {
                loadAttempts = 0
                splashTapHint?.visibility = View.GONE
                startBreathing()
                tryLoad()
            }
        }
    }

    private fun startBreathing() {
        splashMark?.let { mark ->
            mark.clearAnimation()
            mark.setTextColor(ContextCompat.getColor(requireContext(), R.color.splash_accent))
            mark.startAnimation(AlphaAnimation(0.35f, 1f).apply {
                duration = 1600
                repeatMode = Animation.REVERSE
                repeatCount = Animation.INFINITE
            })
        }
    }

    private fun setFailureStyle() {
        splashMark?.let { mark ->
            mark.clearAnimation()
            mark.setTextColor(ContextCompat.getColor(requireContext(), R.color.splash_danger))
            mark.startAnimation(AlphaAnimation(0.3f, 0.6f).apply {
                duration = 800
                repeatMode = Animation.REVERSE
                repeatCount = Animation.INFINITE
            })
        }
    }

    /** Rebuilds the pill group from current prefs + phase. No-op when the
        splash overlay is not showing (pills must never appear over the page). */
    private fun renderSplashPills() {
        val overlay = loadingOverlay ?: return
        if (overlay.visibility != View.VISIBLE) return
        val container = splashPills ?: return
        val specs = splashPillSpecs(
            remoteTargetsList(),
            getString(R.string.splash_pill_local_name),
            getString(R.string.splash_pill_local_addr),
        )
        container.removeAllViews()
        container.visibility = if (specs.isEmpty()) View.GONE else View.VISIBLE
        for (spec in specs) {
            container.addView(buildPill(spec))
        }
        applySplashGeometry(specs.isNotEmpty())
    }

    private fun buildPill(spec: SplashPill): View {
        val pill = layoutInflater.inflate(R.layout.view_splash_pill, splashPills, false)
        val state = splashPillState(spec.key, currentTarget(), currentRemoteName(), splashPhase)
        pill.findViewById<TextView>(R.id.pillName).text = spec.name
        pill.findViewById<TextView>(R.id.pillAddr).text = spec.address
        val dot = pill.findViewById<View>(R.id.pillDot)
        val spin = pill.findViewById<ProgressBar>(R.id.pillSpin)
        if (state == SplashPillState.CONNECTING) { dot.visibility = View.GONE; spin.visibility = View.VISIBLE }
        else { dot.visibility = View.VISIBLE; spin.visibility = View.GONE }
        dot.background = dotDrawable(spec, state)
        pill.background = pillBackground(state)
        pill.isClickable = true
        pill.isFocusable = true
        pill.contentDescription = "${spec.name}, ${spec.address}"
        pill.setOnClickListener { switchToEndpoint(spec.key) }
        return pill
    }

    private fun dp(v: Int): Float = v * resources.displayMetrics.density
    private fun color(c: Int): Int = ContextCompat.getColor(requireContext(), c)

    private fun pillBackground(state: SplashPillState): Drawable {
        val bg = GradientDrawable().apply {
            cornerRadius = dp(26)
            when (state) {
                SplashPillState.CONNECTING, SplashPillState.ACTIVE -> {
                    setStroke(dp(1).toInt(), color(R.color.splash_pill_sel_border))
                    setColor(color(R.color.splash_pill_sel_fill))
                }
                SplashPillState.FAILED -> {
                    setStroke(dp(1).toInt(), color(R.color.splash_pill_fail_border))
                    setColor(color(R.color.splash_pill_fill))
                }
                SplashPillState.IDLE -> {
                    setStroke(dp(1).toInt(), color(R.color.splash_pill_stroke))
                    setColor(color(R.color.splash_pill_fill))
                }
            }
        }
        val r = dp(26)
        val mask = ShapeDrawable(RoundRectShape(floatArrayOf(r, r, r, r, r, r, r, r), null, null))
        return RippleDrawable(ColorStateList.valueOf(color(R.color.splash_ripple)), bg, mask)
    }

    private fun dotDrawable(spec: SplashPill, state: SplashPillState): Drawable =
        GradientDrawable().apply {
            shape = GradientDrawable.OVAL
            setColor(
                when {
                    spec.isLocal -> color(R.color.splash_pill_dot_local)
                    state == SplashPillState.IDLE -> color(R.color.splash_pill_dot_idle)
                    else -> color(R.color.splash_accent) // selected: accent (FAILED keeps accent, red border carries failure)
                }
            )
        }

    /** Wordmark center 50%→34% of overlay height when pills shown; pills top
        = 34% + 78dp, width = min(280dp, overlay − 48dp). Runs in doOnLayout so
        margins land inside the layout pass. */
    private fun applySplashGeometry(showPills: Boolean) {
        loadingOverlay?.doOnLayout { overlay ->
            splashMark?.animate()?.translationY(if (showPills) -0.16f * overlay.height else 0f)
                ?.setDuration(400)?.start()
            splashPills?.let { pills ->
                val lp = pills.layoutParams as FrameLayout.LayoutParams
                lp.topMargin = (0.34f * overlay.height + dp(78)).toInt()
                lp.width = minOf(dp(280).toInt(), overlay.width - dp(48).toInt())
                pills.layoutParams = lp
            }
        }
    }

    private fun tryLoad() {
        migrateLegacyRemote()
        // Every attempt starts from a known state: without this reset, a
        // skipped/duplicated error-page onPageFinished could desync the
        // flag — worst case the splash sticks over a working page.
        lastLoadFailed = false
        loadingOverlay?.visibility = View.VISIBLE
        splashPhase = SplashPhase.CONNECTING
        renderSplashPills()
        webView?.visibility = View.VISIBLE
        val remote = currentRemote()
        webView?.loadUrl(
            buildTargetUrl(currentTarget(), remote?.host ?: "", remote?.port ?: DEFAULT_REMOTE_PORT)
        )
    }

    private fun targetPrefs() =
        requireContext().getSharedPreferences(PREFS_FILE, Context.MODE_PRIVATE)

    /** Scheme+host+port equality — origin comparison for navigation gating.
     *  WebView.getUrl() returns String, WebResourceRequest.getUrl() a Uri. */
    private fun sameOrigin(currentUrl: String?, target: Uri): Boolean {
        if (currentUrl == null) return false
        val current = Uri.parse(currentUrl)
        return current.scheme?.lowercase() == target.scheme?.lowercase() &&
            current.host?.lowercase() == target.host?.lowercase() &&
            current.port == target.port
    }

    private fun currentTarget(): String =
        targetPrefs().getString(KEY_TARGET, TARGET_LOCAL) ?: TARGET_LOCAL

    private fun remoteTargetsList(): List<RemoteTarget> =
        parseRemoteTargets(targetPrefs().getString(KEY_REMOTES, null))

    private fun currentRemoteName(): String =
        targetPrefs().getString(KEY_CURRENT, "") ?: ""

    /** The active endpoint when target == remote, matched by NAME. */
    private fun currentRemote(): RemoteTarget? =
        if (currentTarget() == TARGET_REMOTE) {
            remoteTargetsList().firstOrNull { it.name == currentRemoteName() }
        } else {
            null
        }

    /**
     * One-time upgrade from the single-endpoint prefs: a configured legacy
     * host becomes the first array entry (unmigrated lists only); the old
     * keys are always removed so the migration never re-runs. Runs from
     * tryLoad, before any page or bridge can observe the prefs.
     */
    private fun migrateLegacyRemote() {
        val prefs = targetPrefs()
        if (!prefs.contains(KEY_REMOTE_NAME) && !prefs.contains(KEY_REMOTE_HOST) &&
            !prefs.contains(KEY_REMOTE_PORT)
        ) {
            return
        }
        if (remoteTargetsList().isEmpty()) {
            legacyRemoteTarget(
                prefs.getString(KEY_REMOTE_NAME, "") ?: "",
                prefs.getString(KEY_REMOTE_HOST, "") ?: "",
                prefs.getInt(KEY_REMOTE_PORT, DEFAULT_REMOTE_PORT),
            )?.let {
                // Seed wui_current too: a legacy target=remote must keep
                // pointing at the migrated entry, whose lookup is by NAME.
                prefs.edit()
                    .putString(KEY_REMOTES, serializeRemoteTargets(listOf(it)))
                    .putString(KEY_CURRENT, it.name)
                    .apply()
            }
        }
        prefs.edit()
            .remove(KEY_REMOTE_NAME)
            .remove(KEY_REMOTE_HOST)
            .remove(KEY_REMOTE_PORT)
            .apply()
    }

    /**
     * Pill tap: flip target prefs, then boot-state reload. Keys always come
     * from the rendered spec list, so no unknown-name path exists here.
     */
    private fun switchToEndpoint(key: String) {
        val prefs = targetPrefs()
        if (key == TARGET_LOCAL) {
            prefs.edit().putString(KEY_TARGET, TARGET_LOCAL).apply()
        } else {
            prefs.edit()
                .putString(KEY_TARGET, TARGET_REMOTE)
                .putString(KEY_CURRENT, key)
                .apply()
        }
        reloadToTarget()
    }

    /**
     * Reload helper after a pref flip (bridge switchTo, pill tap):
     * back to the boot state, then load the (new) target's URL. onPageFinished
     * re-runs the theme + target injections on the fresh page.
     */
    private fun reloadToTarget() {
        handler.removeCallbacksAndMessages(null)
        loadAttempts = 0
        splashTapHint?.visibility = View.GONE
        loadingOverlay?.setOnClickListener(null) // stale tap-to-retry must not fire mid-connect
        startBreathing()
        tryLoad()
    }

    override fun onConfigurationChanged(newConfig: Configuration) {
        super.onConfigurationChanged(newConfig)
        // Notify the web of the system flip; the WUI's GBotNative bridge
        // reports back the resolved theme and NativeThemeBridge updates the
        // status-bar icons. Do NOT set icons from the system theme here:
        // with an explicit user pref (dark/light) the system value is wrong.
        // newConfig is the config the system actually delivered — the
        // authoritative value for THIS flip (it is also how the synthetic
        // dispatch after a pin re-pushes the wui's own report; see
        // applyWuiTheme).
        applySystemTheme(webView, newConfig.uiMode and Configuration.UI_MODE_NIGHT_MASK)
        // Re-derive splash pill geometry for the new overlay bounds while the
        // splash is up (rotation mid-connect).
        if (loadingOverlay?.visibility == View.VISIBLE) renderSplashPills()
    }

    /** The system theme's UI_MODE_NIGHT_* flag, read from the APPLICATION
     *  context's resources. appcompat 1.6.1 applies an explicit night mode by
     *  overriding the ACTIVITY's resources in place (no recreation —
     *  MainActivity's configChanges covers uiMode), so once applyWuiTheme has
     *  pinned a mode, the fragment's own resources.configuration.uiMode
     *  reports the PINNED value — pushing that through
     *  __gbotApplySystemTheme would freeze the wui's "system" preference at
     *  the pin instead of following the system. The application context is
     *  never overridden, so this read keeps tracking the system. */
    internal fun systemUiModeFlag(): Int =
        requireContext().applicationContext.resources.configuration.uiMode and
            Configuration.UI_MODE_NIGHT_MASK

    /** Injects the system theme so the wui's resolveTheme('system') follows
     *  the SYSTEM (see systemUiModeFlag), never the app's possibly-pinned
     *  uiMode. nightFlag lets onConfigurationChanged pass the config the
     *  system just delivered instead of the helper's read. */
    private fun applySystemTheme(view: WebView?, nightFlag: Int = systemUiModeFlag()) {
        val isLight = nightFlag == Configuration.UI_MODE_NIGHT_NO
        view?.evaluateJavascript(
            "window.__gbotApplySystemTheme && window.__gbotApplySystemTheme($isLight);",
            null,
        )
    }

    // The payload is ONE JSON object {target, current, remotes} delivered as
    // a quoted JS string literal — Gson's string serialization is JSON-strict
    // (JSON strings are valid JS string literals, and Gson escapes U+2028/
    // 2029 too), so the user-controlled remote NAME can never break out of
    // the literal.
    private fun applyTarget(view: WebView?) {
        val payload = JsonObject()
        payload.addProperty("target", currentTarget())
        payload.addProperty("current", currentRemoteName())
        val remotes = JsonArray()
        for (t in remoteTargetsList()) {
            val obj = JsonObject()
            obj.addProperty("name", t.name)
            obj.addProperty("host", t.host)
            obj.addProperty("port", t.port)
            remotes.add(obj)
        }
        payload.add("remotes", remotes)
        view?.evaluateJavascript(
            "window.__gbotApplyTarget && window.__gbotApplyTarget(${Gson().toJson(payload.toString())});",
            null,
        )
    }

    private fun updateStatusBarIcons() {
        val isLight = (resources.configuration.uiMode and Configuration.UI_MODE_NIGHT_MASK) ==
            Configuration.UI_MODE_NIGHT_NO
        activity?.window?.let { window ->
            WindowInsetsControllerCompat(window, window.decorView).isAppearanceLightStatusBars = isLight
        }
    }

    // Test seam for the AppCompatDelegate handoff (same idiom as
    // ArtifactDownloader.requestRender): production reaches the real static;
    // the theme tests count invocations to pin the redundant-call guard.
    internal var nightModeApplier: (Int) -> Unit = AppCompatDelegate::setDefaultNightMode

    /**
     * Legacy force-dark, driven by THEME STATE. Algorithmic darkening (wired
     * above) is Chromium-gated to targetSdk >= 33 — this app deliberately
     * targets 28 (W^X sideload exemption) — and there the WebView's
     * prefers-color-scheme does NOT follow the app uiMode, so for apps that
     * switch themes themselves developer.android.com/guide/webapps/dark-theme
     * prescribes exactly these deprecated calls: FORCE_DARK_ON/OFF from the
     * theme report, plus DARK_STRATEGY_WEB_THEME_DARKENING_ONLY (the renamed
     * FORCE_DARK_STRATEGY_WEB_CONTENT_DARKENING) so the WebView honors the
     * page's prefers-color-scheme — the page renders its OWN dark theme, no
     * heuristic inversion, no <meta name="color-scheme"> tag required.
     * Deprecated ≠ inert here: below targetSdk 33 these are the ONLY
     * functional darkening calls, on every current WebView APK.
     */
    @Suppress("DEPRECATION")
    private fun applyWebDark(view: WebView, dark: Boolean) {
        val settings = view.settings
        if (WebViewFeature.isFeatureSupported(WebViewFeature.FORCE_DARK)) {
            WebSettingsCompat.setForceDark(
                settings,
                if (dark) WebSettingsCompat.FORCE_DARK_ON else WebSettingsCompat.FORCE_DARK_OFF,
            )
        }
        if (dark && WebViewFeature.isFeatureSupported(WebViewFeature.FORCE_DARK_STRATEGY)) {
            WebSettingsCompat.setForceDarkStrategy(
                settings,
                WebSettingsCompat.DARK_STRATEGY_WEB_THEME_DARKENING_ONLY,
            )
        }
    }

    /**
     * WUI theme report handler: NativeThemeBridge.onThemeChanged hops here
     * onto the main thread (WebView's JavaBridge thread must not touch the
     * window / AppCompatDelegate), and the theme tests call it directly.
     * Besides the status-bar icons it also drives the WebView's legacy
     * force-dark state (applyWebDark) and flips the app's night mode so
     * WebView algorithmic darkening follows the WUI theme once a future
     * targetSdk bump makes that feature live.
     */
    internal fun applyWuiTheme(dark: Boolean) {
        isDarkTheme = dark
        // Re-applied on EVERY report (the setter is idempotent) so a theme
        // flip lands even when the night-mode guard below short-circuits.
        webView?.let { applyWebDark(it, dark) }
        activity?.window?.let { window ->
            WindowInsetsControllerCompat(window, window.decorView)
                .isAppearanceLightStatusBars = !dark
        }
        val mode = if (dark) AppCompatDelegate.MODE_NIGHT_YES else AppCompatDelegate.MODE_NIGHT_NO
        if (AppCompatDelegate.getDefaultNightMode() == mode) return
        // This flip is not loop-free, it converges: appcompat overrides the
        // activity's resources in place (no recreation — MainActivity's
        // configChanges covers uiMode) and dispatches a synthetic
        // onConfigurationChanged, which re-pushes the uiMode the wui just
        // reported; the wui re-reports the same theme and the redundancy
        // guard above short-circuits — one extra round trip per flip, then a
        // fixed point. Genuine system flips keep flowing because the push
        // reads the application-context uiMode, which appcompat never
        // overrides (see systemUiModeFlag).
        nightModeApplier(mode)
    }

    /**
     * Exposed to the WUI as window.GBotNative. Called on WebView's
     * JavaBridge background thread — hop to main before touching the window.
     */
    private inner class NativeThemeBridge {
        @JavascriptInterface
        fun onThemeChanged(isDark: Boolean) {
            activity?.runOnUiThread { applyWuiTheme(isDark) }
        }

        // JSON array of configured remote endpoints for the settings REMOTE
        // card's prefill. Reads prefs directly on the bridge thread —
        // SharedPreferences is thread-safe and this must not depend on the
        // fragment being attached.
        @JavascriptInterface
        fun getRemoteTargets(): String =
            context?.getSharedPreferences(PREFS_FILE, Context.MODE_PRIVATE)
                ?.getString(KEY_REMOTES, null)?.takeIf { it.isNotBlank() } ?: "[]"

        // WUI restart button's Android path: app-supervised REUSEPORT
        // handover (the daemon-side tableflip path is a no-go here — its
        // child is an orphan the phantom process killer reaps). Fire and
        // forget: the page observes the predecessor's 1012 WS close, the
        // same flow as the POST /api/admin/restart path on desktop.
        @JavascriptInterface
        fun restartDaemon() {
            val app = context?.applicationContext ?: return
            Thread {
                GbotProcess.restartSupervised(app) { }
            }.start()
        }

        // Persist the WHOLE endpoint list (settings card saves all entries in
        // one shot). Returns false when validation failed (reason surfaced as
        // a Kotlin toast) so the page can skip its own saved-toast.
        @JavascriptInterface
        fun setRemoteTargets(json: String): Boolean {
            if (json.isBlank()) {
                activity?.runOnUiThread {
                    Toast.makeText(context, MSG_HOST_INVALID, Toast.LENGTH_SHORT).show()
                }
                return false
            }
            val targets = parseRemoteTargets(json)
            val error = validateRemoteTargets(targets)
            if (error != null) {
                activity?.runOnUiThread {
                    Toast.makeText(context, error, Toast.LENGTH_SHORT).show()
                }
                return false
            }
            // Store edge-trimmed values — validation judges trimmed input,
            // so stored data and the switchTo lookup below stay consistent.
            // context prefs, NOT targetPrefs(): the bridge thread must not
            // depend on the fragment being attached (requireContext would
            // throw once detached).
            val prefs = context?.getSharedPreferences(PREFS_FILE, Context.MODE_PRIVATE)
                ?: return false
            val normalized = targets.map { RemoteTarget(it.name.trim(), it.host.trim(), it.port) }
            val editor = prefs.edit()
                .putString(KEY_REMOTES, serializeRemoteTargets(normalized))
            reconcileTargetAfterSave(
                prefs.getString(KEY_TARGET, TARGET_LOCAL) ?: TARGET_LOCAL,
                prefs.getString(KEY_CURRENT, "") ?: "",
                normalized,
            )?.let { editor.putString(KEY_TARGET, it) }
            editor.apply()
            // Re-inject so the wordmark label and popup context reflect a
            // renamed/deleted active endpoint immediately — the page itself
            // never re-fires onPageFinished after a settings save.
            activity?.runOnUiThread { applyTarget(webView) }
            return true
        }

        // Target switch from the header popup: "local" flips back to the
        // local daemon; anything else is looked up BY NAME in the endpoint
        // list. Unknown names toast no-op (stale popup). Either way the
        // WebView reloads to the new target's URL.
        @JavascriptInterface
        fun switchTo(name: String) {
            activity?.runOnUiThread {
                val prefs = targetPrefs()
                if (name == TARGET_LOCAL) {
                    prefs.edit().putString(KEY_TARGET, TARGET_LOCAL).apply()
                } else {
                    val match = remoteTargetsList().firstOrNull { it.name == name }
                    if (match == null) {
                        Toast.makeText(
                            context, context?.getString(R.string.toast_endpoint_not_found, name),
                            Toast.LENGTH_SHORT,
                        ).show()
                        return@runOnUiThread
                    }
                    prefs.edit()
                        .putString(KEY_TARGET, TARGET_REMOTE)
                        .putString(KEY_CURRENT, match.name)
                        .apply()
                }
                reloadToTarget()
            }
        }
    }

    /**
     * Exposed to the WUI as window.GBotShare: message long-press → PNG /
     * markdown-file share sheet. shareImage runs on the WebView JavaBridge
     * thread — decode + file write happen there (plain IO), startActivity
     * must hop to main (window touch) via runOnUiThread, same as
     * NativeThemeBridge. Payload sanitizing lives in top-level functions of
     * ShareBridge.kt so plain-JUnit covers it.
     */
    private inner class ShareBridge {
        @JavascriptInterface
        fun shareImage(dataUrl: String, fileName: String) {
            GbotProcess.appendEvent("share", "called, file=$fileName, ${dataUrl.length} chars")
            val ctx = context ?: run {
                GbotProcess.appendEvent("share", "no context")
                return
            }
            val bytes = decodeShareDataUrl(dataUrl) ?: run {
                GbotProcess.appendEvent("share: rejected payload")
                return
            }
            val dir = File(ctx.cacheDir, "share").apply { mkdirs() }
            val file = File(dir, sanitizeShareFileName(fileName))
            file.writeBytes(bytes)
            activity?.runOnUiThread {
                val uri = FileProvider.getUriForFile(ctx, "${ctx.packageName}.fileprovider", file)
                val send = Intent(Intent.ACTION_SEND).apply {
                    type = "image/png"
                    putExtra(Intent.EXTRA_STREAM, uri)
                    addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
                }
                try {
                    activity?.startActivity(Intent.createChooser(send, null))
                } catch (e: Exception) {
                    GbotProcess.appendEvent("share: ${e.message}")
                }
            }
        }

        @JavascriptInterface
        fun shareText(content: String, fileName: String) {
            GbotProcess.appendEvent("share-md", "called, file=$fileName, ${content.length} chars")
            val ctx = context ?: run {
                GbotProcess.appendEvent("share-md", "no context")
                return
            }
            // Same thread model as shareImage: plain IO on the JavaBridge
            // thread, UI work hopped to main.
            val file = writeShareText(ctx.cacheDir, content, fileName)
            activity?.runOnUiThread {
                val uri = FileProvider.getUriForFile(ctx, "${ctx.packageName}.fileprovider", file)
                val send = buildShareTextSendIntent(uri)
                try {
                    activity?.startActivity(Intent.createChooser(send, null))
                } catch (e: Exception) {
                    GbotProcess.appendEvent("share-md: ${e.message}")
                }
            }
        }
    }

    /**
     * Start native capture into the live port. false (→ JS sttInitFailed)
     * when the port has not handshoken or AudioRecord refuses the route.
     * The sink/level closures read voiceReplyProxy AT POST TIME so frames
     * always route to the current page's port — a proxy from a dead page
     * makes Chromium drop the message, and the null after a navigation
     * drops it here. start() may join a stale capture thread for up to 1s
     * inside the lock (JavaBridge thread): only the start-races-exit corner
     * ever pays it, the normal path is 0ms.
     */
    private fun startVoiceCapture(): Boolean = synchronized(voiceLock) {
        if (voiceReplyProxy == null) return false
        val app = context?.applicationContext ?: return false
        val capture = voiceCapture ?: VoiceCapture(
            app,
            sink = { frame -> handler.post { voiceReplyProxy?.postMessage(frame) } },
            level = { v -> handler.post { voiceReplyProxy?.postMessage(levelJson(v)) } },
        ).also { voiceCapture = it }
        capture.start()
    }

    /**
     * Idempotent stop. May join the capture thread for up to 500ms — the
     * plan's accepted trade: a fire-and-forget variant would break the
     * onDestroyView "stop the mic BEFORE clearing the handler and destroying
     * the WebView" ordering and could leave the privacy indicator on
     * indefinitely, which is worse than one bounded stall.
     */
    private fun stopVoiceCapture() {
        synchronized(voiceLock) {
            voiceCapture?.stop()
            voiceCapture = null
        }
    }

    /**
     * Exposed to the WUI as window.GBotVoice (control plane; the PCM frames
     * ride window.GBotVoicePort). Called on WebView's JavaBridge thread —
     * the permission launch must hop to the UI thread, and the context must
     * never come from requireContext() (the fragment may be detached by the
     * time the dialog answers), same contract as NativeThemeBridge.
     */
    private inner class GBotVoiceBridge {
        @JavascriptInterface
        fun hasMicPermission(): Boolean =
            context?.let {
                ContextCompat.checkSelfPermission(it, Manifest.permission.RECORD_AUDIO) ==
                    PackageManager.PERMISSION_GRANTED
            } ?: false

        @JavascriptInterface
        fun requestMicPermission() {
            activity?.runOnUiThread {
                if (context == null) return@runOnUiThread
                if (hasMicPermission()) {
                    // Already granted (e.g. a prior WebView session): answer
                    // immediately, no dialog.
                    webView?.evaluateJavascript(voicePermissionScript(true), null)
                } else {
                    voicePermissionLauncher.launch(Manifest.permission.RECORD_AUDIO)
                }
            }
        }

        @JavascriptInterface
        fun start(): Boolean = startVoiceCapture()

        @JavascriptInterface
        fun stop() {
            stopVoiceCapture()
        }
    }

    private fun openCustomTab(url: Uri) {
        // Follow the WUI-resolved theme (web is the single source of truth);
        // dark matches the splash/WUI palette byte-for-byte via splash_bg.
        val scheme = if (isDarkTheme) CustomTabsIntent.COLOR_SCHEME_DARK else CustomTabsIntent.COLOR_SCHEME_LIGHT
        val params = CustomTabColorSchemeParams.Builder()
            .setToolbarColor(
                ContextCompat.getColor(
                    requireContext(),
                    if (isDarkTheme) R.color.splash_bg else android.R.color.white,
                ),
            )
            .build()
        val intent = CustomTabsIntent.Builder()
            .setInitialActivityHeightPx(
                resources.displayMetrics.heightPixels / 2,
                CustomTabsIntent.ACTIVITY_HEIGHT_ADJUSTABLE,
            )
            .setToolbarCornerRadiusDp(16)
            .setDefaultColorSchemeParams(params)
            .setColorScheme(scheme)
            // setData + startActivityForResult-style launch: the partial-tab
            // contract. launchUrl() (plain startActivity) makes Chrome ignore
            // the height and open full-screen.
            .build()
        intent.intent.data = url
        customTabLauncher.launch(intent.intent)
    }

    override fun onDestroyView() {
        // Mic FIRST: stop the AudioRecord before clearing the queued frame
        // posts and destroying the WebView — the reverse order would let
        // the capture thread keep posting into a dead view, and the
        // privacy indicator would outlive the page that asked for it.
        stopVoiceCapture()
        voiceReplyProxy = null
        handler.removeCallbacksAndMessages(null)
        // A detached-but-alive WebView keeps its page (and WebSockets)
        // running — the source of phantom chat-slot clients. Destroy it.
        webView?.destroy()
        webView = null
        loadingOverlay = null
        splashMark = null
        splashPills = null
        splashTapHint = null
        super.onDestroyView()
    }
}
