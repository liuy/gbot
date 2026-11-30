package com.gbot.android

import com.google.common.truth.Truth.assertThat
import org.junit.Test

/**
 * Pure logic for the WUI target switch (local daemon vs user-configured
 * remote daemon). Companion-level like ConnectionForegroundService's
 * resolveTarget — plain JUnit, no Robolectric (its native binder does not
 * load on arm64 Termux JVMs).
 */
class ChatFragmentTargetUrlTest {
	@Test
	fun localTarget_buildsTheLocalDaemonUrl() {
		assertThat(ChatFragment.buildTargetUrl("local", "", 8765)).isEqualTo("http://127.0.0.1:8765/")
	}

	@Test
	fun localTarget_ignoresRemoteConfigEvenWhenPresent() {
		assertThat(ChatFragment.buildTargetUrl("local", "nas.box", 9000))
			.isEqualTo("http://127.0.0.1:8765/")
	}

	@Test
	fun remoteTarget_buildsHostPortUrl() {
		assertThat(ChatFragment.buildTargetUrl("remote", "192.168.1.20", 9000))
			.isEqualTo("http://192.168.1.20:9000/")
		assertThat(ChatFragment.buildTargetUrl("remote", "nas.box.local", 8765))
			.isEqualTo("http://nas.box.local:8765/")
	}

	@Test
	fun remoteTarget_blankHost_degradesToTheLocalUrl() {
		assertThat(ChatFragment.buildTargetUrl("remote", "", 8765)).isEqualTo("http://127.0.0.1:8765/")
		assertThat(ChatFragment.buildTargetUrl("remote", "   ", 8765)).isEqualTo("http://127.0.0.1:8765/")
	}

    @Test
    fun schemeAuthorityWithItsOwnPort_winsOverThePortField_slashesCollapsed() {
        assertThat(ChatFragment.buildTargetUrl("remote", "https://machine.ts.net:8443", 1))
            .isEqualTo("https://machine.ts.net:8443/")
        assertThat(ChatFragment.buildTargetUrl("remote", "https://machine.ts.net:8443///", 1))
            .isEqualTo("https://machine.ts.net:8443/")
        assertThat(ChatFragment.buildTargetUrl("remote", "http://nas.box:9000/base", 1))
            .isEqualTo("http://nas.box:9000/base/")
        // Anchored: a scheme embedded mid-host is a bare host.
        assertThat(ChatFragment.buildTargetUrl("remote", "evil.box/https://inner", 9000))
            .isEqualTo("http://evil.box/https://inner:9000/")
        assertThat(ChatFragment.buildTargetUrl("remote", "http://[::1]:9000", 1))
            .isEqualTo("http://[::1]:9000/")
    }

    @Test
    fun schemeHostWithoutItsOwnPort_takesTheEnteredPort_theFieldsDescribeOneOrigin() {
        // http://IP + a port field used to navigate to scheme-default 80,
        // where no daemon listens.
        assertThat(ChatFragment.buildTargetUrl("remote", "http://100.127.196.67", 1234))
            .isEqualTo("http://100.127.196.67:1234/")
        assertThat(ChatFragment.buildTargetUrl("remote", "https://machine.ts.net", 443))
            .isEqualTo("https://machine.ts.net:443/")
        assertThat(ChatFragment.buildTargetUrl("remote", "http://nas.box/base", 9000))
            .isEqualTo("http://nas.box:9000/base/")
        // The port separator test runs on the userinfo-stripped hostport:
        // [::1]'s colons and user:pass@'s are not port separators.
        assertThat(ChatFragment.buildTargetUrl("remote", "http://[::1]", 8765))
            .isEqualTo("http://[::1]:8765/")
        assertThat(ChatFragment.buildTargetUrl("remote", "http://user:pass@nas.box", 9000))
            .isEqualTo("http://user:pass@nas.box:9000/")
    }

    @Test
    fun schemeHostWithMissingPort_zeroKeepsTheSchemeDefault() {
        assertThat(ChatFragment.buildTargetUrl("remote", "https://machine.ts.net", 0))
            .isEqualTo("https://machine.ts.net/")
    }

    @Test
    fun unknownTarget_degradesToTheLocalUrl() {
		assertThat(ChatFragment.buildTargetUrl("bogus", "nas.box", 9000))
			.isEqualTo("http://127.0.0.1:8765/")
	}
}
