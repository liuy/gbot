package com.gbot.android

import com.google.common.truth.Truth.assertThat
import org.junit.Test

/**
 * Companion-level pure functions of the native STT wiring — plain JUnit,
 * no Robolectric (same contract as ChatFragmentTargetUrlTest). The bridge
 * registration / proxy lifecycle is WebView-glue, covered by the device
 * matrix.
 */
class ChatFragmentVoiceTest {

	@Test
	fun permissionScript_grantedInjectsTheGuardedCall() {
		assertThat(ChatFragment.voicePermissionScript(true)).isEqualTo(
			"window.__gbotVoicePermissionResult && window.__gbotVoicePermissionResult(true);"
		)
	}

	@Test
	fun permissionScript_deniedInjectsTheGuardedCall() {
		assertThat(ChatFragment.voicePermissionScript(false)).isEqualTo(
			"window.__gbotVoicePermissionResult && window.__gbotVoicePermissionResult(false);"
		)
	}

	@Test
	fun levelJson_halfIsPointDecimalWithFourPlaces() {
		assertThat(ChatFragment.levelJson(0.5f)).isEqualTo("{\"type\":\"level\",\"v\":0.5000}")
	}

	@Test
	fun levelJson_nonIntegerTruncatesAtFourPlaces() {
		// 1/3 = 0.3333… — %.4f pins the truncation; together with the test
		// above this nails the point decimal, the four places, and the key
		// order (a comma-locale format would fail either test).
		assertThat(ChatFragment.levelJson(1f / 3f)).isEqualTo("{\"type\":\"level\",\"v\":0.3333}")
	}

	@Test
	fun bridgeNames_matchTheJsSideConstants() {
		// The JS detector (stt_native.ts) reads exactly these names; a
		// rename here must be a conscious two-sided change.
		assertThat(ChatFragment.VOICE_BRIDGE_NAME).isEqualTo("GBotVoice")
		assertThat(ChatFragment.VOICE_PORT_NAME).isEqualTo("GBotVoicePort")
	}
}
