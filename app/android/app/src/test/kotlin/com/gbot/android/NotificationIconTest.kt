package com.gbot.android

import android.app.NotificationManager
import android.content.Context
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.Robolectric
import org.robolectric.RobolectricTestRunner
import org.robolectric.annotation.Config
import java.lang.reflect.Method
import com.google.common.truth.Truth.assertThat
import com.gbot.android.service.ConnectionForegroundService

/**
 * Notifications must carry OUR launcher icon. Both posters used android.R
 * stock drawables (ic_menu_share), which render as a foreign system glyph in
 * the tray — pins the launcher icon on every notification the service builds.
 */
@RunWith(RobolectricTestRunner::class)
@Config(sdk = [28])
class NotificationIconTest {

	/** Icon.getResId() is hidden on SDK stubs; reflect it in Robolectric. */
	private fun resIdOf(n: android.app.Notification): Int {
		val m: Method = n.smallIcon.javaClass.getMethod("getResId")
		return m.invoke(n.smallIcon) as Int
	}

	@Test
	fun statusNotification_usesLauncherIcon() {
		val svc = Robolectric.setupService(ConnectionForegroundService::class.java)
		val n = svc.buildStatusNotification("127.0.0.1", 8765, ArtifactDownloader.DownloadState.Idle)
		assertThat(resIdOf(n)).isEqualTo(R.drawable.ic_launcher_foreground)
	}

	@Test
	fun postedNotification_isReachableThroughNotificationManager() {
		val svc = Robolectric.setupService(ConnectionForegroundService::class.java)
		val n = svc.buildStatusNotification("127.0.0.1", 8765, ArtifactDownloader.DownloadState.Idle)
		// buildStatusNotification is the single content source; this pins that
		// whatever it returns is what actually reaches the tray pipeline.
		val nm = svc.getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
		nm.notify(1001, n)
		val all = org.robolectric.Shadows.shadowOf(nm).allNotifications
		assertThat(all).hasSize(1)
		assertThat(resIdOf(all[0])).isEqualTo(R.drawable.ic_launcher_foreground)
	}
}
