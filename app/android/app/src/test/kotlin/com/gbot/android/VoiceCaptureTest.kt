package com.gbot.android

import android.media.AudioDeviceInfo
import com.google.common.truth.Truth.assertThat
import org.junit.Test

/**
 * Pure logic only: assembler framing and the level math. The AudioRecord
 * build / read loop / thread parking are hardware-facing — Robolectric's
 * AudioRecord shadow is a hollow stub that would only test the mock — the
 * device matrix (M1-M6 in the plan) covers them, the same boundary
 * ChatFragment's WebView wiring already has.
 */
class VoiceCaptureTest {

	@Test
	fun assembler_fullBlock_slicesIntoThreeExactFramesWithRemainder64() {
		val a = PcmFrameAssembler(512)
		val frames = a.push(ShortArray(1600), 1600)
		assertThat(frames.size).isEqualTo(3)
		assertThat(a.pending()).isEqualTo(64) // 1600 − 3×512
		for (f in frames) {
			assertThat(f.size).isEqualTo(1024) // 512 samples × 2 bytes
		}
	}

	@Test
	fun assembler_bytesAreLittleEndian() {
		val a = PcmFrameAssembler(512)
		val frames = a.push(ShortArray(512) { 0x0102 }, 512)
		assertThat(frames.size).isEqualTo(1)
		val f = frames[0]
		assertThat(f[0]).isEqualTo(0x02.toByte())
		assertThat(f[1]).isEqualTo(0x01.toByte())
		assertThat(f[1022]).isEqualTo(0x02.toByte())
		assertThat(f[1023]).isEqualTo(0x01.toByte())
	}

	@Test
	fun assembler_negativeSamplesWrapToSignedLittleEndian() {
		val a = PcmFrameAssembler(4)
		val frames = a.push(shortArrayOf(-32767, -1, 1, 32767), 4)
		assertThat(frames.size).isEqualTo(1)
		val f = frames[0]
		assertThat(f[0]).isEqualTo(0x01.toByte()) // -32767 → 0x8001
		assertThat(f[1]).isEqualTo(0x80.toByte())
		assertThat(f[2]).isEqualTo(0xff.toByte()) // -1 → 0xffff
		assertThat(f[3]).isEqualTo(0xff.toByte())
		assertThat(f[4]).isEqualTo(0x01.toByte()) // 1
		assertThat(f[5]).isEqualTo(0x00.toByte())
		assertThat(f[6]).isEqualTo(0xff.toByte()) // 32767 → 0x7fff
		assertThat(f[7]).isEqualTo(0x7f.toByte())
	}

	@Test
	fun assembler_carriesTheTailAcrossBlocks() {
		val a = PcmFrameAssembler(512)
		assertThat(a.push(ShortArray(200) { 1 }, 200)).isEmpty()
		assertThat(a.pending()).isEqualTo(200)
		val frames = a.push(ShortArray(312) { 2 }, 312)
		assertThat(frames.size).isEqualTo(1)
		val f = frames[0]
		assertThat(f[0]).isEqualTo(1.toByte())
		assertThat(f[398]).isEqualTo(1.toByte()) // sample 199 (block A tail) low byte
		assertThat(f[399]).isEqualTo(0.toByte()) // sample 199 high byte
		assertThat(f[400]).isEqualTo(2.toByte()) // sample 200 (block B head) low byte
		assertThat(f[1022]).isEqualTo(2.toByte()) // sample 511 low byte
		assertThat(f[1023]).isEqualTo(0.toByte()) // sample 511 high byte
	}

	@Test
	fun assembler_emptyPushEmitsNothing() {
		val a = PcmFrameAssembler(512)
		assertThat(a.push(ShortArray(1600), 0)).isEmpty()
		assertThat(a.pending()).isEqualTo(0)
	}

	@Test
	fun assembler_partialTailStaysPendingUntilDropped() {
		// The stop spec anchor: a sub-frame tail is never emitted — a stop
		// simply abandons it.
		val a = PcmFrameAssembler(512)
		assertThat(a.push(ShortArray(511) { 7 }, 511)).isEmpty()
		assertThat(a.pending()).isEqualTo(511)
	}

	@Test
	fun pcmLevel_silenceReadsZero() {
		assertThat(pcmLevel(ShortArray(1600), 1600)).isWithin(1e-6f).of(0f)
	}

	@Test
	fun pcmLevel_fullScaleClampsToOne() {
		val s = ShortArray(1600) { if (it % 2 == 0) 32767 else -32767 }
		assertThat(pcmLevel(s, 1600)).isEqualTo(1f)
	}

	@Test
	fun pcmLevel_tenthScaleSitsNearZeroPoint32() {
		assertThat(pcmLevel(ShortArray(1600) { 3277 }, 1600)).isWithin(1e-3f).of(0.31999f)
	}

	@Test
	fun pcmLevel_emptyReadReadsZero() {
		assertThat(pcmLevel(ShortArray(16), 0)).isEqualTo(0f)
	}

	// Route priority: BT SCO > wired > builtin. Fed with plain Ints (the
	// identity typeOf) because AudioDeviceInfo cannot be constructed
	// off-device (hidden constructor); production passes getDevices() with
	// { it.type }. The constants below are compile-time inlined ints.

	@Test
	fun selectInputDevice_btScoWinsEvenWhenListedLast() {
		val picked = selectInputDevice(
			listOf(
				AudioDeviceInfo.TYPE_BUILTIN_MIC,
				AudioDeviceInfo.TYPE_WIRED_HEADSET,
				AudioDeviceInfo.TYPE_BLUETOOTH_SCO,
			),
		) { it }
		assertThat(picked).isEqualTo(AudioDeviceInfo.TYPE_BLUETOOTH_SCO)
	}

	@Test
	fun selectInputDevice_wiredHeadsetBeatsBuiltinMic() {
		val picked = selectInputDevice(
			listOf(
				AudioDeviceInfo.TYPE_BUILTIN_MIC,
				AudioDeviceInfo.TYPE_WIRED_HEADSET,
			),
		) { it }
		assertThat(picked).isEqualTo(AudioDeviceInfo.TYPE_WIRED_HEADSET)
	}

	@Test
	fun selectInputDevice_builtinMicAloneStillSelected() {
		val picked = selectInputDevice(listOf(AudioDeviceInfo.TYPE_BUILTIN_MIC)) { it }
		assertThat(picked).isEqualTo(AudioDeviceInfo.TYPE_BUILTIN_MIC)
	}

	@Test
	fun selectInputDevice_emptyInputListYieldsNull() {
		assertThat(selectInputDevice(emptyList<Int>()) { it }).isNull()
	}

	@Test
	fun selectInputDevice_noKnownTypeYieldsNull() {
		assertThat(selectInputDevice(listOf(1999, 2000)) { it }).isNull()
	}

	// SCO wait: sleep is injected, so no test ever really waits. The exact
	// sleep counts pin the poll cadence and force the post-budget final
	// check (a plain while-budget loop without it would report 4 polls
	// here, not 5).

	@Test
	fun awaitSco_timesOutAfterFullBudgetWithoutLinking() {
		val sleeps = mutableListOf<Long>()
		val linked = awaitScoConnected(
			connected = { false },
			sleep = { sleeps.add(it) },
			budgetMs = 100,
			stepMs = 20,
		)
		assertThat(linked).isFalse()
		assertThat(sleeps).isEqualTo(listOf(20L, 20L, 20L, 20L, 20L))
	}

	@Test
	fun awaitSco_returnsAsSoonAsTheLinkComesUp() {
		var polls = 0
		val sleeps = mutableListOf<Long>()
		val linked = awaitScoConnected(
			connected = { (++polls) >= 3 },
			sleep = { sleeps.add(it) },
			budgetMs = 1000,
			stepMs = 100,
		)
		assertThat(linked).isTrue()
		assertThat(polls).isEqualTo(3)
		assertThat(sleeps).isEqualTo(listOf(100L, 100L))
	}

	@Test
	fun awaitSco_alreadyLinkedNeverSleeps() {
		var polls = 0
		val linked = awaitScoConnected(
			connected = { (++polls) == 1 },
			sleep = { error("link already up — must not sleep") },
			budgetMs = 1000,
			stepMs = 100,
		)
		assertThat(linked).isTrue()
		assertThat(polls).isEqualTo(1)
	}
}
