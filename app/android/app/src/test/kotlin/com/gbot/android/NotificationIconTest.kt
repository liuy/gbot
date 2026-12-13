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
 * Notifications must carry the dedicated notification bitmap (drawable-nodpi),
 * never a mipmap id: on API 26+ R.mipmap.ic_launcher resolves to the adaptive
 * XML (anydpi-v26 outranks density PNGs) and SystemUI cannot render an
 * AdaptiveIconDrawable as the small icon — it silently falls back to the OEM
 * default icon (the "MD" blob, 2026-12-12). Both posters used android.R stock
 * drawables before; these pins hold the fix.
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
	fun downloadNotification_usesNotificationBitmap() {
		val svc = Robolectric.setupService(ConnectionForegroundService::class.java)
		val n = svc.buildDownloadNotification(
			ArtifactDownloader.DownloadState.Downloading("icon-pin.bin", 1, 1024, 0L)
		)
		assertThat(n).isNotNull()
		assertThat(resIdOf(n!!)).isEqualTo(R.drawable.ic_gbot)
	}

	@Test
	fun notificationBitmap_decodesToARealBitmap() {
		// The failure mode that actually shipped: a resource that resolves to
		// XML (adaptive/vector) decodes to null and SystemUI falls back to the
		// default icon. Do NOT assert this on R.mipmap.ic_launcher — on API 28
		// Robolectric that resolves to the anydpi-v26 XML and is null by design.
		val svc = Robolectric.setupService(ConnectionForegroundService::class.java)
		val bmp = android.graphics.BitmapFactory.decodeResource(svc.resources, R.drawable.ic_gbot)
		assertThat(bmp).isNotNull()
		assertThat(bmp.width).isEqualTo(192)
	}

	@Test
	fun postedNotification_isReachableThroughNotificationManager() {
		val svc = Robolectric.setupService(ConnectionForegroundService::class.java)
		val n = svc.buildDownloadNotification(
			ArtifactDownloader.DownloadState.Downloading("icon-pin.bin", 1, 1024, 0L)
		)
		// buildDownloadNotification is the download card's single content
		// source; this pins that whatever it returns is what actually reaches
		// the tray pipeline.
		assertThat(n).isNotNull()
		val nm = svc.getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
		nm.notify(ConnectionForegroundService.DOWNLOAD_NOTIFICATION_ID, n!!)
		val all = org.robolectric.Shadows.shadowOf(nm).allNotifications
		assertThat(all).hasSize(1)
		assertThat(resIdOf(all[0])).isEqualTo(R.drawable.ic_gbot)
	}
}
