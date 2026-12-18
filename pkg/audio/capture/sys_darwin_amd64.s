//go:build darwin

#include "textflag.h"

TEXT AudioQueueNewInput_trampoline<>(SB),NOSPLIT,$0-0
	JMP	ca_AudioQueueNewInput(SB)
GLOBL	·fnAudioQueueNewInput(SB), RODATA, $8
DATA	·fnAudioQueueNewInput(SB)/8, $AudioQueueNewInput_trampoline<>(SB)

TEXT AudioQueueAllocateBuffer_trampoline<>(SB),NOSPLIT,$0-0
	JMP	ca_AudioQueueAllocateBuffer(SB)
GLOBL	·fnAudioQueueAllocateBuffer(SB), RODATA, $8
DATA	·fnAudioQueueAllocateBuffer(SB)/8, $AudioQueueAllocateBuffer_trampoline<>(SB)

TEXT AudioQueueEnqueueBuffer_trampoline<>(SB),NOSPLIT,$0-0
	JMP	ca_AudioQueueEnqueueBuffer(SB)
GLOBL	·fnAudioQueueEnqueueBuffer(SB), RODATA, $8
DATA	·fnAudioQueueEnqueueBuffer(SB)/8, $AudioQueueEnqueueBuffer_trampoline<>(SB)

TEXT AudioQueueStart_trampoline<>(SB),NOSPLIT,$0-0
	JMP	ca_AudioQueueStart(SB)
GLOBL	·fnAudioQueueStart(SB), RODATA, $8
DATA	·fnAudioQueueStart(SB)/8, $AudioQueueStart_trampoline<>(SB)

TEXT AudioQueueStop_trampoline<>(SB),NOSPLIT,$0-0
	JMP	ca_AudioQueueStop(SB)
GLOBL	·fnAudioQueueStop(SB), RODATA, $8
DATA	·fnAudioQueueStop(SB)/8, $AudioQueueStop_trampoline<>(SB)

TEXT AudioQueueDispose_trampoline<>(SB),NOSPLIT,$0-0
	JMP	ca_AudioQueueDispose(SB)
GLOBL	·fnAudioQueueDispose(SB), RODATA, $8
DATA	·fnAudioQueueDispose(SB)/8, $AudioQueueDispose_trampoline<>(SB)

TEXT AudioObjectGetPropertyDataSize_trampoline<>(SB),NOSPLIT,$0-0
	JMP	ca_AudioObjectGetPropertyDataSize(SB)
GLOBL	·fnAudioObjectGetPropertyDataSize(SB), RODATA, $8
DATA	·fnAudioObjectGetPropertyDataSize(SB)/8, $AudioObjectGetPropertyDataSize_trampoline<>(SB)

TEXT AudioObjectGetPropertyData_trampoline<>(SB),NOSPLIT,$0-0
	JMP	ca_AudioObjectGetPropertyData(SB)
GLOBL	·fnAudioObjectGetPropertyData(SB), RODATA, $8
DATA	·fnAudioObjectGetPropertyData(SB)/8, $AudioObjectGetPropertyData_trampoline<>(SB)

TEXT CFStringGetCString_trampoline<>(SB),NOSPLIT,$0-0
	JMP	ca_CFStringGetCString(SB)
GLOBL	·fnCFStringGetCString(SB), RODATA, $8
DATA	·fnCFStringGetCString(SB)/8, $CFStringGetCString_trampoline<>(SB)

TEXT CFRelease_trampoline<>(SB),NOSPLIT,$0-0
	JMP	ca_CFRelease(SB)
GLOBL	·fnCFRelease(SB), RODATA, $8
DATA	·fnCFRelease(SB)/8, $CFRelease_trampoline<>(SB)

TEXT DispatchSemaphoreCreate_trampoline<>(SB),NOSPLIT,$0-0
	JMP	ca_dispatch_semaphore_create(SB)
GLOBL	·fnDispatchSemaphoreCreate(SB), RODATA, $8
DATA	·fnDispatchSemaphoreCreate(SB)/8, $DispatchSemaphoreCreate_trampoline<>(SB)

TEXT DispatchSemaphoreWait_trampoline<>(SB),NOSPLIT,$0-0
	JMP	ca_dispatch_semaphore_wait(SB)
GLOBL	·fnDispatchSemaphoreWait(SB), RODATA, $8
DATA	·fnDispatchSemaphoreWait(SB)/8, $DispatchSemaphoreWait_trampoline<>(SB)

TEXT DispatchSemaphoreSignal_trampoline<>(SB),NOSPLIT,$0-0
	JMP	ca_dispatch_semaphore_signal(SB)
GLOBL	·fnDispatchSemaphoreSignal(SB), RODATA, $8
DATA	·fnDispatchSemaphoreSignal(SB)/8, $DispatchSemaphoreSignal_trampoline<>(SB)

TEXT DispatchRelease_trampoline<>(SB),NOSPLIT,$0-0
	JMP	ca_dispatch_release(SB)
GLOBL	·fnDispatchRelease(SB), RODATA, $8
DATA	·fnDispatchRelease(SB)/8, $DispatchRelease_trampoline<>(SB)

// void queueCallback(queueRing *ring, AudioQueueRef aq, AudioQueueBufferRef buf)
// System V ABI: DI = ring, DX = buf. x86 stores are not reordered with other
// stores, so the plain store of head publishes the buffer. Tail-calls
// dispatch_semaphore_signal(ring->sem).
TEXT queueCallback<>(SB),NOSPLIT|NOFRAME,$0
	MOVL	8(DI), AX
	MOVL	AX, CX
	ANDL	$63, CX
	MOVQ	DX, 16(DI)(CX*8)
	INCL	AX
	MOVL	AX, 8(DI)
	MOVQ	0(DI), DI
	JMP	ca_dispatch_semaphore_signal(SB)

GLOBL	·queueCallbackAddr(SB), RODATA, $8
DATA	·queueCallbackAddr(SB)/8, $queueCallback<>(SB)
