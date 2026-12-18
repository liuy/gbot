/* Golden generator for pkg/audio/capture/codec_test.go.
 *
 * Runs miniaudio's ma_data_converter over a fixed input and writes each case
 * as two raw files: <name>.in (the input in its native format) and <name>.out
 * (the 16 kHz mono s16le output). The Go test compares byte-exact, so the Go
 * port never recomputes float math here and a wrong coefficient, shift or
 * rounding mode in codec.go shows up as a sample mismatch.
 *
 * Regenerate:
 *   gcc -O2 -I"$HOME/repos/miniaudio" -o /tmp/golden_gen \
 *       pkg/audio/capture/testdata/golden/golden_gen.c -lm -lpthread
 *   /tmp/golden_gen pkg/audio/capture/testdata/golden
 *
 * Reference: miniaudio 0.11.26 (877ea4a7), ~/repos/miniaudio/miniaudio.h.
 * lpfOrder = 4 is the device path's default (MA_DEFAULT_RESAMPLER_LPF_ORDER);
 * the converter's own config default is 1, which is why it is set explicitly.
 * The *_lpf1 and *_lpf3 cases keep orders 1 and 3 to pin the odd-order path
 * (one ma_lpf1 section ahead of the biquads, and the odd-order Butterworth
 * angle for the biquads themselves).
 *
 * f32_3ch_16k_dc_neg is input-only: the C's mono mixdown divides the channel
 * sum as ma_uint32 (miniaudio.h 55886), which turns a negative sum into a
 * huge unsigned quotient; the Go port divides signed on purpose (codec.go
 * mixMono). The C's output is printed for the record, not written as a .out.
 */
#define MINIAUDIO_IMPLEMENTATION
#include "miniaudio.h"

#include <math.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

typedef float (*gen_fn)(ma_uint32 i, ma_uint32 c);

static float sine1k(ma_uint32 i, ma_uint32 c, ma_uint32 rate) {
    (void)c;
    return 0.5f * sinf(2.0f * 3.14159265f * 1000.0f * i / rate);
}
static float sine1k_48k(ma_uint32 i, ma_uint32 c) { return sine1k(i, c, 48000); }
static float sine1k_44k1(ma_uint32 i, ma_uint32 c) { return sine1k(i, c, 44100); }
static float sine1k_16k(ma_uint32 i, ma_uint32 c) { return sine1k(i, c, 16000); }
static float sine1k_8k(ma_uint32 i, ma_uint32 c) { return sine1k(i, c, 8000); }
static float dc_half(ma_uint32 i, ma_uint32 c) { (void)i; (void)c; return 0.5f; }
static float impulse7(ma_uint32 i, ma_uint32 c) { (void)c; return i == 7 ? 0.9f : 0.0f; }
static float antisym(ma_uint32 i, ma_uint32 c) { (void)i; return c == 0 ? 0.5f : -0.5f; }
/* Three asymmetric channels: the sum is negative for the first eight frames
 * (-0.9 + 0.5 + 0.3) and positive afterwards (-0.9 + 0.5 + 0.7). */
static float dc3_neg(ma_uint32 i, ma_uint32 c) {
    switch (c) {
        case 0: return -0.9f;
        case 1: return 0.5f;
        default: return i < 8 ? 0.3f : 0.7f;
    }
}

static int write_case(const char* dir, const char* name, ma_format fin, ma_uint32 chin, ma_uint32 rate,
                      ma_uint32 frames, ma_uint32 lpfOrder, int inputOnly, gen_fn gen) {
    ma_data_converter_config cfg = ma_data_converter_config_init(fin, ma_format_s16, chin, 1, rate, 16000);
    cfg.resampling.linear.lpfOrder = lpfOrder;
    ma_data_converter conv;
    ma_result r = ma_data_converter_init(&cfg, NULL, &conv);
    if (r != MA_SUCCESS) {
        fprintf(stderr, "%s: init failed: %d\n", name, r);
        return 1;
    }

    size_t bpf = ma_get_bytes_per_frame(fin, chin);
    ma_uint8* in = (ma_uint8*)calloc(frames, bpf);
    for (ma_uint32 i = 0; i < frames; i++) {
        for (ma_uint32 c = 0; c < chin; c++) {
            float v = gen(i, c);
            size_t s = (size_t)i * chin + c;
            switch (fin) {
                case ma_format_f32: ((float*)in)[s] = v; break;
                case ma_format_s16: ((ma_int16*)in)[s] = (ma_int16)(v * 32767.0f); break;
                case ma_format_s24: {
                    ma_int32 x = (ma_int32)(v * 8388607.0f);
                    in[s * 3 + 0] = (ma_uint8)(x & 0xFF);
                    in[s * 3 + 1] = (ma_uint8)((x >> 8) & 0xFF);
                    in[s * 3 + 2] = (ma_uint8)((x >> 16) & 0xFF);
                    break;
                }
                case ma_format_s32: ((ma_int32*)in)[s] = (ma_int32)(v * 2147483647.0); break;
                case ma_format_u8:  in[s] = (ma_uint8)(v * 127.0f + 128); break;
                default: fprintf(stderr, "%s: unsupported format %d\n", name, fin); return 1;
            }
        }
    }

    ma_uint64 cap = (ma_uint64)frames * 2 + 64;
    ma_int16* out = (ma_int16*)calloc(cap, 2);
    ma_uint64 nin = frames, nout = cap;
    r = ma_data_converter_process_pcm_frames(&conv, in, &nin, out, &nout);
    if (r != MA_SUCCESS) {
        fprintf(stderr, "%s: process failed: %d\n", name, r);
        return 1;
    }
    if (nin != frames) {
        fprintf(stderr, "%s: consumed %llu of %u input frames\n", name, (unsigned long long)nin, frames);
        return 1;
    }

    char path[512];
    snprintf(path, sizeof path, "%s/%s.in", dir, name);
    FILE* f = fopen(path, "wb");
    if (!f) { perror(path); return 1; }
    fwrite(in, bpf, frames, f);
    fclose(f);
    printf("%s %llu %llu path=%d lpfOrder=%u\n", name, (unsigned long long)nin, (unsigned long long)nout, (int)conv.executionPath, lpfOrder);
    if (inputOnly) {
        printf("  input-only; the C's unsigned mixdown gives:");
        for (ma_uint64 i = 0; i < nout && i < 16; i++) {
            printf(" %d", out[i]);
        }
        printf("\n");
    } else {
        snprintf(path, sizeof path, "%s/%s.out", dir, name);
        f = fopen(path, "wb");
        if (!f) { perror(path); return 1; }
        fwrite(out, 2, nout, f);
        fclose(f);
    }

    ma_data_converter_uninit(&conv, NULL);
    free(in);
    free(out);
    return 0;
}

/* write_lpf2_sections prints the second-order sections a Butterworth low-pass
 * of the given order is built from, exactly as ma_linear_resampler_set_rate_internal
 * and ma_lpf_reinit__internal derive them (miniaudio.h 53295-53308, 48292-48303):
 * the rates are GCD-reduced, the filter runs at max(in, out) with cutoff
 * min(in, out) * 0.5. Even order gives a_k = (1 + 2k) * pi / (order * 2); odd
 * order (lpf1Count == 1) gives a_k = (1 + k) * pi / order. q_k = 1 / (2 * cos(a_k)).
 * One line per section, in cascade order: the design values, then the
 * fixed-point coefficients ma_lpf2_init hands the s16 runtime. */
static int write_lpf2_sections(FILE* f, ma_uint32 rateIn, ma_uint32 rateOut, ma_uint32 order) {
    ma_uint32 gcf = ma_gcf_u32(rateIn, rateOut);
    ma_uint32 in = rateIn / gcf, out = rateOut / gcf;
    ma_uint32 lpfSampleRate = in > out ? in : out;
    double cutoff = (double)(in < out ? in : out) * 0.5;
    ma_uint32 lpf1Count = order % 2;   /* ma_lpf_calculate_sub_lpf_counts (48145) */

    for (ma_uint32 ilpf2 = 0; ilpf2 < order / 2; ilpf2++) {
        double a;
        /* Tempting to use 0.707107, but won't result in a Butterworth filter if the order is > 2. */
        if (lpf1Count == 1) {
            a = (1 + ilpf2*1) * (MA_PI_D/(order*1));   /* Odd order. */
        } else {
            a = (1 + ilpf2*2) * (MA_PI_D/(order*2));   /* Even order. */
        }
        double q = 1 / (2 * ma_cosd(a));
        ma_lpf2_config lpf2Config = ma_lpf2_config_init(ma_format_s16, 1, lpfSampleRate, cutoff, q);
        ma_biquad_config bq = ma_lpf2__get_biquad_config(&lpf2Config);
        ma_lpf2 lpf2;
        ma_result r = ma_lpf2_init(&lpf2Config, NULL, &lpf2);
        if (r != MA_SUCCESS) {
            fprintf(stderr, "lpf2 init failed: %d\n", r);
            return 1;
        }
        fprintf(f, "%u %u %u %u %.17g %.17g %.17g %.17g %.17g %.17g %.17g %.17g %d %d %d %d %d\n",
                rateIn, rateOut, order, ilpf2, q, bq.b0, bq.b1, bq.b2, bq.a0, bq.a1, bq.a2, cutoff,
                lpf2.bq.b0.s32, lpf2.bq.b1.s32, lpf2.bq.b2.s32, lpf2.bq.a1.s32, lpf2.bq.a2.s32);
        ma_lpf2_uninit(&lpf2, NULL);
    }
    return 0;
}

int main(int argc, char** argv) {
    if (argc != 2) {
        fprintf(stderr, "usage: %s <output-dir>\n", argv[0]);
        return 2;
    }
    const char* dir = argv[1];
    struct {
        const char* name;
        ma_format format;
        ma_uint32 channels, rate, frames, lpfOrder;
        int inputOnly;
        gen_fn gen;
    } cases[] = {
        {"f32_stereo_48k_dc",       ma_format_f32, 2, 48000, 300, 4, 0, dc_half},
        {"f32_stereo_48k_sine1k",   ma_format_f32, 2, 48000, 480, 4, 0, sine1k_48k},
        {"f32_mono_44k1_sine1k",    ma_format_f32, 1, 44100, 441, 4, 0, sine1k_44k1},
        {"f32_mono_48k_impulse7",   ma_format_f32, 1, 48000, 30,  4, 0, impulse7},
        {"f32_stereo_48k_antisym",  ma_format_f32, 2, 48000, 96,  4, 0, antisym},
        {"s16_stereo_48k_dc",       ma_format_s16, 2, 48000, 96,  4, 0, dc_half},
        {"s24_mono_48k_dc",         ma_format_s24, 1, 48000, 96,  4, 0, dc_half},
        {"s32_mono_48k_dc",         ma_format_s32, 1, 48000, 96,  4, 0, dc_half},
        {"u8_mono_48k_dc",          ma_format_u8,  1, 48000, 96,  4, 0, dc_half},
        {"f32_mono_16k_sine1k",     ma_format_f32, 1, 16000, 16,  4, 0, sine1k_16k},
        {"s16_mono_16k_dc",         ma_format_s16, 1, 16000, 16,  4, 0, dc_half},
        {"f32_stereo_16k_dc",       ma_format_f32, 2, 16000, 16,  4, 0, dc_half},
        {"f32_mono_8k_sine1k",      ma_format_f32, 1, 8000,  48,  4, 0, sine1k_8k},
        /* Odd order: one first-order section (ma_lpf1) ahead of the cascade. */
        {"f32_mono_48k_dc_lpf1",    ma_format_f32, 1, 48000, 96,  1, 0, dc_half},
        {"f32_mono_48k_dc_lpf3",    ma_format_f32, 1, 48000, 96,  3, 0, dc_half},
        /* The signed-mixdown divergence; .in only, see the header. */
        {"f32_3ch_16k_dc_neg",      ma_format_f32, 3, 16000, 16,  4, 1, dc3_neg},
    };
    for (size_t i = 0; i < sizeof(cases) / sizeof(cases[0]); i++) {
        if (write_case(dir, cases[i].name, cases[i].format, cases[i].channels, cases[i].rate, cases[i].frames, cases[i].lpfOrder, cases[i].inputOnly, cases[i].gen) != 0) {
            return 1;
        }
    }
    char path[512];
    snprintf(path, sizeof path, "%s/lpf2_sections.txt", dir);
    FILE* f = fopen(path, "w");
    if (!f) { perror(path); return 1; }
    fprintf(f, "# rateIn rateOut order section q b0 b1 b2 a0 a1 a2 cutoff fp_b0 fp_b1 fp_b2 fp_a1 fp_a2\n");
    int rc = write_lpf2_sections(f, 48000, 16000, 4);
    rc |= write_lpf2_sections(f, 44100, 16000, 4);
    rc |= write_lpf2_sections(f, 48000, 16000, 3);
    fclose(f);
    return rc;
}
