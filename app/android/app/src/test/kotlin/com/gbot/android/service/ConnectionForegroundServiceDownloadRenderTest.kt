package com.gbot.android.service
import android.app.Notification
import android.app.NotificationManager
import android.content.Intent
import androidx.test.core.app.ApplicationProvider
import com.gbot.android.ArtifactDownloader
import com.gbot.android.FakeMediaProvider
import com.gbot.android.GbotProcess
import com.gbot.android.installFakeMediaStore
import com.gbot.android.startServer
import com.google.common.truth.Truth.assertThat
import org.junit.After
import org.junit.Before
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.Robolectric
import org.robolectric.RobolectricTestRunner
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config
import java.util.concurrent.atomic.AtomicReference
/**
 * Download progress renders on its own card (id 1002, the downloader's
 * channel, notify-demo style: title = filename, "done/total MB", progress
 * bar) — the minimized FGS card (id 1001) carries connection text only and is
 * never clobbered by progress. These tests drive the real downloader against
 * a real loopback server with the real service registered as renderer.
 */
@RunWith(RobolectricTestRunner::class)
@Config(sdk = [33])
class ConnectionForegroundServiceDownloadRenderTest {
	private lateinit var service: ConnectionForegroundService
	private lateinit var ctx: android.content.Context
	private lateinit var nm: NotificationManager
	private lateinit var media: FakeMediaProvider
	@Before
	fun setUp() {
		ctx = ApplicationProvider.getApplicationContext()
		GbotProcess.logBuffer.setLength(0)
		ArtifactDownloader.state.set(ArtifactDownloader.DownloadState.Idle)
		nm = ctx.getSystemService(NotificationManager::class.java)
		media = installFakeMediaStore(ctx)
		service = Robolectric.buildService(ConnectionForegroundService::class.java).create().get()
	}
	@After
	fun tearDown() {
		// A test may have replaced the service's own hook with a wrapper.
		ArtifactDownloader.requestRender = null
		assertThat(ArtifactDownloader.awaitIdle()).isTrue()
		service.onDestroy()
	}
	private fun startServiceOn(port: Int) {
		val intent = Intent(ctx, ConnectionForegroundService::class.java)
			.putExtra(ConnectionForegroundService.EXTRA_HOST, "127.0.0.1")
			.putExtra(ConnectionForegroundService.EXTRA_PORT, port)
		service.onStartCommand(intent, 0, 0)
	}
	@Test
	fun downloadingState_showsFilenameAndProgressOnTheDownloadCard() {
		val port = freeUnusedPort()
		startServiceOn(port)
		val body = ByteArray(2 * 1024 * 1024) { (it % 251).toByte() }
		val server = startServer(body)
		try {
			val midRun = AtomicReference<Notification?>(null)
			val midState = AtomicReference<ArtifactDownloader.DownloadState.Downloading?>(null)
			// Same behavior as the service's own hook (renderDownloadNotification
			// is the service's real update path) plus a capture of what was
			// actually posted while the state was Downloading. The first chunk
			// always renders: run() resets the progress throttle to 0.
			ArtifactDownloader.requestRender = {
				service.renderDownloadNotification()
				val downloading = ArtifactDownloader.state.get()
					as? ArtifactDownloader.DownloadState.Downloading
				if (downloading != null) {
					midState.set(downloading)
					midRun.set(shadowOf(nm).getNotification(ConnectionForegroundService.DOWNLOAD_NOTIFICATION_ID))
				}
			}
			val reason = ArtifactDownloader.run(ctx, server.url("dl-live.zip"), "dl-live.zip", null, 0)
			assertThat(reason).isNull()
			val notification = midRun.get()
			assertThat(notification)
				.isNotNull()
			val snapshot = midState.get()
			assertThat(snapshot).isNotNull()
			assertThat(snapshot!!.name).isEqualTo("dl-live.zip")
			assertThat(snapshot.bytesTotal).isEqualTo(2L * 1024 * 1024)
			assertThat(snapshot.bytesDone).isIn(1L..2L * 1024 * 1024)
			val extras = notification!!.extras
			// Notify-demo style: the title IS the filename, the text is the
			// MB pair, no "downloading" prefix anywhere.
			assertThat(extras.getString(Notification.EXTRA_TITLE)).isEqualTo("dl-live.zip")
			// MB, not raw bytes: a byte-count text here is the unit bug the
			// demo contract ("62/67 MB") rules out.
			assertThat(extras.getString(Notification.EXTRA_TEXT))
				.isEqualTo("${snapshot.bytesDone / (1024L * 1024)}/${snapshot.bytesTotal / (1024L * 1024)} MB")
			// The posted bar mirrors the published state exactly.
			assertThat(extras.getInt(Notification.EXTRA_PROGRESS_MAX))
				.isEqualTo(snapshot.bytesTotal.toInt())
			assertThat(extras.getInt(Notification.EXTRA_PROGRESS))
				.isEqualTo(snapshot.bytesDone.toInt())
			assertThat(extras.getBoolean(Notification.EXTRA_PROGRESS_INDETERMINATE)).isFalse()
			// The minimized FGS card keeps its connection form — progress never
			// clobbers it.
			val status = shadowOf(nm).getNotification(ConnectionForegroundService.NOTIFICATION_ID)
			assertThat(status!!.extras.getString(Notification.EXTRA_TITLE)).isEqualTo("GBot is running")
		} finally {
			server.stop()
		}
	}
	@Test
	fun finishedState_cancelsTheDownloadCardAndKeepsTheConnectionCard() {
		val port = freeUnusedPort()
		startServiceOn(port)
		val server = startServer(ByteArray(64))
		try {
			// The service's own hook (registered in onCreate) does the renders.
			val reason = ArtifactDownloader.run(ctx, server.url("dl-done.zip"), "dl-done.zip", null, 0)

			assertThat(reason).isNull()

			// The download card is cancelled once no bytes are moving.
			assertThat(shadowOf(nm).getNotification(ConnectionForegroundService.DOWNLOAD_NOTIFICATION_ID))
				.isNull()
			val notification = shadowOf(nm).getNotification(ConnectionForegroundService.NOTIFICATION_ID)
			assertThat(notification).isNotNull()
			assertThat(notification!!.extras.getString(Notification.EXTRA_TITLE))
				.isEqualTo("GBot is running")
			assertThat(notification.extras.getString(Notification.EXTRA_TEXT))
				.isEqualTo("Connected to gbot on port $port")
			// No progress bar survives the download.
			assertThat(notification.extras.getInt(Notification.EXTRA_PROGRESS)).isEqualTo(0)
			assertThat(notification.extras.getInt(Notification.EXTRA_PROGRESS_MAX)).isEqualTo(0)
		} finally {
			server.stop()
		}
	}
	@Test
	fun buildDownloadNotification_unknownTotalRendersIndeterminateProgress() {
		val notification = service.buildDownloadNotification(
			ArtifactDownloader.DownloadState.Downloading("big.bin", 1000, -1, 123L),
		)!!
		assertThat(notification.extras.getString(Notification.EXTRA_TITLE)).isEqualTo("big.bin")
		assertThat(notification.extras.getString(Notification.EXTRA_TEXT)).isEqualTo("0/0 MB")
		assertThat(notification.extras.getBoolean(Notification.EXTRA_PROGRESS_INDETERMINATE)).isTrue()
		// A negative max would be nonsense on screen — unknown clamps to 0.
		assertThat(notification.extras.getInt(Notification.EXTRA_PROGRESS_MAX)).isEqualTo(0)
		assertThat(notification.extras.getInt(Notification.EXTRA_PROGRESS)).isEqualTo(1000)
	}
	@Test
	fun buildDownloadNotification_idleAndFinishedReturnNull() {
		assertThat(service.buildDownloadNotification(ArtifactDownloader.DownloadState.Idle)).isNull()
		assertThat(service.buildDownloadNotification(ArtifactDownloader.DownloadState.Finished)).isNull()
	}
	@Test
	fun buildStatusNotification_idleAndFinishedRenderTheConnectionForm() {
		val idle = service.buildStatusNotification("127.0.0.1", 8765)
		assertThat(idle.extras.getString(Notification.EXTRA_TITLE)).isEqualTo("GBot is running")
		assertThat(idle.extras.getString(Notification.EXTRA_TEXT))
			.isEqualTo("Connected to gbot on port 8765")
		assertThat(idle.extras.getInt(Notification.EXTRA_PROGRESS_MAX)).isEqualTo(0)
	}
	@Test
	fun buildStatusNotification_originHostRendersTheDialedOrigin() {
		// A scheme authority without its own port dials the entered port — the
		// status text names that real origin (targetLabel's merged form).
		val idle = service.buildStatusNotification("https://machine.ts.net", 8765)
		assertThat(idle.extras.getString(Notification.EXTRA_TEXT))
			.isEqualTo("Connected to gbot at https://machine.ts.net:8765")
	}
	private fun freeUnusedPort(): Int =
		java.net.ServerSocket(0).use { it.localPort }
}
