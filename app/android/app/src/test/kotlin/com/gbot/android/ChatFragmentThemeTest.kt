package com.gbot.android

import android.content.res.Configuration
import android.webkit.WebView
import androidx.appcompat.app.AppCompatDelegate
import androidx.fragment.app.FragmentActivity
import androidx.webkit.WebSettingsCompat
import androidx.webkit.WebViewFeature
import com.google.common.truth.Truth.assertThat
import org.junit.Before
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.Robolectric
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config

/**
 * The WUI theme report → WebView dark-mode + app night-mode sync
 * (applyWuiTheme, the logic NativeThemeBridge.onThemeChanged hops to): the
 * report must drive the WebView's legacy force-dark state — what actually
 * takes light web content (the OC console iframe) dark at targetSdk 28 —
 * and reach AppCompatDelegate exactly once per theme change (kept wired for
 * a future targetSdk bump, where algorithmic darkening goes live). Plus the
 * reverse direction: the system theme the app PUSHES to the wui must keep
 * reporting the SYSTEM value after the pin. Robolectric, like
 * ChatFragmentDownloadGateTest.
 */
@RunWith(RobolectricTestRunner::class)
@Config(sdk = [33])
class ChatFragmentThemeTest {

	private lateinit var activity: FragmentActivity
	private lateinit var fragment: ChatFragment
	private lateinit var webView: WebView

	@Before
	fun setUp() {
		// sDefaultNightMode is process-global and outlives a test method —
		// reset to the app's untouched startup value so the guard's baseline
		// is deterministic regardless of test order.
		AppCompatDelegate.setDefaultNightMode(AppCompatDelegate.MODE_NIGHT_FOLLOW_SYSTEM)
		activity = Robolectric.buildActivity(FragmentActivity::class.java).setup().get()
		fragment = ChatFragment()
		activity.supportFragmentManager.beginTransaction().add(fragment, "chat").commitNow()
		webView = fragment.requireView().findViewById(R.id.webView)
	}

	@Test
	fun themeReport_mapsDarkToNightYesAndLightToNightNo() {
		fragment.applyWuiTheme(true)
		assertThat(AppCompatDelegate.getDefaultNightMode())
			.isEqualTo(AppCompatDelegate.MODE_NIGHT_YES)
		fragment.applyWuiTheme(false)
		assertThat(AppCompatDelegate.getDefaultNightMode())
			.isEqualTo(AppCompatDelegate.MODE_NIGHT_NO)
	}

	@Test
	@Suppress("DEPRECATION")
	fun webViewInit_seedsForceDarkOnBeforeAnyReport() {
		// setUp attached the fragment but no wui report has run: the default
		// dark theme state must already be forced onto the WebView so the
		// initial render is correct before NativeThemeBridge fires once.
		// RoboWebSettings starts at FORCE_DARK_AUTO, so an init-site that
		// never applies force-dark fails right here.
		assertThat(WebSettingsCompat.getForceDark(webView.settings))
			.isEqualTo(WebSettingsCompat.FORCE_DARK_ON)
	}

	@Test
	@Suppress("DEPRECATION")
	fun themeReport_mapsDarkToForceDarkOnAndLightToForceDarkOff() {
		// RoboWebSettings stores force-dark for real and WebSettingsCompat
		// reaches it through the framework path, so the ON/OFF state is
		// observable. DARK_STRATEGY_*, by contrast, has no framework API
		// (WebView-glue only) — unsupported under Robolectric, and that
		// unsupportedness is itself pinned: an applyWebDark that called
		// setForceDarkStrategy without the isFeatureSupported guard would
		// throw UnsupportedOperationException at the first applyWuiTheme.
		fragment.applyWuiTheme(true)
		assertThat(WebSettingsCompat.getForceDark(webView.settings))
			.isEqualTo(WebSettingsCompat.FORCE_DARK_ON)
		if (WebViewFeature.isFeatureSupported(WebViewFeature.FORCE_DARK_STRATEGY)) {
			assertThat(WebSettingsCompat.getForceDarkStrategy(webView.settings))
				.isEqualTo(WebSettingsCompat.DARK_STRATEGY_WEB_THEME_DARKENING_ONLY)
		}

		fragment.applyWuiTheme(false)
		assertThat(WebSettingsCompat.getForceDark(webView.settings))
			.isEqualTo(WebSettingsCompat.FORCE_DARK_OFF)
	}

	@Test
	fun unchangedReport_appliesNightModeOnlyOncePerChange() {
		val applied = mutableListOf<Int>()
		// The stub updates the real static so the guard judges the true app
		// state while counting every handoff — a missing guard shows up as
		// duplicate entries, a wrong comparison target as missing ones.
		fragment.nightModeApplier = { mode ->
			AppCompatDelegate.setDefaultNightMode(mode)
			applied.add(mode)
		}

		fragment.applyWuiTheme(true)
		fragment.applyWuiTheme(true)
		assertThat(applied).containsExactly(AppCompatDelegate.MODE_NIGHT_YES)

		fragment.applyWuiTheme(false)
		assertThat(applied)
			.containsExactly(AppCompatDelegate.MODE_NIGHT_YES, AppCompatDelegate.MODE_NIGHT_NO)
			.inOrder()
	}

	@Test
	fun pinnedNightMode_systemUiModeFlagKeepsReportingTheSystemValue() {
		// Pin via the wui report — the production entry point. On device,
		// appcompat also overrides the activity's resources to the pinned
		// mode afterwards, so any read of the fragment's (activity's)
		// resources from here on reports the PINNED value, not the system's.
		fragment.applyWuiTheme(true)
		assertThat(AppCompatDelegate.getDefaultNightMode())
			.isEqualTo(AppCompatDelegate.MODE_NIGHT_YES)
		// System theme = the OPPOSITE of the pin. RuntimeEnvironment updates
		// the application configuration in place, the same object the
		// on-device system flip would land in.
		RuntimeEnvironment.setQualifiers("notnight")
		assertThat(fragment.systemUiModeFlag())
			.isEqualTo(Configuration.UI_MODE_NIGHT_NO)
		// Robolectric 4.11 limitation (probed empirically): the activity and
		// application contexts share ONE Resources object and appcompat takes
		// the recreate path instead of the in-place override, so this test
		// cannot go red against a revert to the fragment-resources read —
		// that corruption is only observable on device. It DOES red-light the
		// other corruptible sources: the pinned static below, and any cached
		// flag instead of the application config.
		assertThat(AppCompatDelegate.getDefaultNightMode())
			.isEqualTo(AppCompatDelegate.MODE_NIGHT_YES)
	}

	@Test
	fun configurationChange_pushesTheUiModeTheSystemDelivered() {
		// System is light here (Robolectric default); a config arrives
		// carrying DARK — the shape appcompat's synthetic dispatch has after
		// a dark wui report pins the app. The push must use the DELIVERED
		// flag: a resources read would push this system's light value, and on
		// device the pinned one.
		val delivered = Configuration(activity.resources.configuration).apply {
			uiMode = (uiMode and Configuration.UI_MODE_NIGHT_MASK.inv()) or
				Configuration.UI_MODE_NIGHT_YES
		}
		fragment.onConfigurationChanged(delivered)
		assertThat(shadowOf(webView).lastEvaluatedJavascript)
			.isEqualTo("window.__gbotApplySystemTheme && window.__gbotApplySystemTheme(false);")
	}
}
