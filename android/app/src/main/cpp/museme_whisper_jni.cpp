// MuseME offline speech-to-text: JNI bridge over whisper.cpp (ggml CPU only).
//
// Kotlin side (declared exactly like this):
//   package com.medev.museme
//   object WhisperNative {
//       external fun transcribe(modelPath: String, pcm: FloatArray,
//                               language: String, threads: Int): String?
//   }
// The app loads this library with System.loadLibrary("museme_whisper").
//
// Contract:
//   - modelPath: path to a ggml whisper model file (e.g. ggml-tiny-q5_1.bin),
//     downloaded/stored by the app; the model is NOT bundled in the APK/.so.
//   - pcm: 16 kHz mono float samples in [-1, 1].
//   - language: pinned language code, one of "en", "fr", "ar" (no auto-detect).
//   - threads: worker threads, clamped to [1, 8] (<= 0 means 4).
//   - Returns the trimmed transcript ("" if nothing was recognised),
//     or null on any error (bad args, model load failure, decode failure).
//
// The whisper context is cached by model path: repeated calls with the same
// path reuse it (model load is the expensive part); a different path frees the
// old context first. All calls are serialised on one mutex because a whisper
// context is not thread-safe. Transcript text is never logged (privacy);
// only lengths/timings go to logcat under tag "MuseMEWhisper".

#include <jni.h>
#include <android/log.h>

#include <chrono>
#include <cctype>
#include <mutex>
#include <string>
#include <vector>

#include "whisper.h"

#define LOG_TAG "MuseMEWhisper"
#define LOGI(...) __android_log_print(ANDROID_LOG_INFO, LOG_TAG, __VA_ARGS__)
#define LOGE(...) __android_log_print(ANDROID_LOG_ERROR, LOG_TAG, __VA_ARGS__)

namespace {

std::mutex g_mutex;
whisper_context * g_ctx = nullptr;
std::string g_ctx_path;
bool g_log_installed = false;

// Route whisper.cpp/ggml logging to logcat instead of stderr (which Android
// discards). ggml messages already carry their own trailing newline.
void whisper_log_to_logcat(ggml_log_level level, const char * text, void * /*user_data*/) {
    if (text == nullptr) return;
    int prio = ANDROID_LOG_INFO;
    if (level == GGML_LOG_LEVEL_ERROR) prio = ANDROID_LOG_ERROR;
    else if (level == GGML_LOG_LEVEL_WARN) prio = ANDROID_LOG_WARN;
    else if (level == GGML_LOG_LEVEL_DEBUG) prio = ANDROID_LOG_DEBUG;
    __android_log_print(prio, LOG_TAG, "%s", text);
}

std::string trim(const std::string & s) {
    size_t begin = 0;
    size_t end = s.size();
    while (begin < end && std::isspace(static_cast<unsigned char>(s[begin]))) ++begin;
    while (end > begin && std::isspace(static_cast<unsigned char>(s[end - 1]))) --end;
    return s.substr(begin, end - begin);
}

bool supported_language(const std::string & language) {
    return language == "en" || language == "fr" || language == "ar";
}

// Caller must hold g_mutex. Returns the cached context for `path`, loading
// (and freeing any previously cached model) as needed, or nullptr on error.
whisper_context * context_for_path(const std::string & path) {
    if (g_ctx != nullptr && g_ctx_path == path) {
        return g_ctx;
    }
    if (g_ctx != nullptr) {
        LOGI("model path changed, freeing cached context");
        whisper_free(g_ctx);
        g_ctx = nullptr;
        g_ctx_path.clear();
    }
    if (!g_log_installed) {
        whisper_log_set(whisper_log_to_logcat, nullptr);
        g_log_installed = true;
    }
    whisper_context_params cparams = whisper_context_default_params();
    cparams.use_gpu = false;     // CPU-only build; no GPU backend compiled in
    cparams.flash_attn = false;  // keep the plain CPU path
    const auto t0 = std::chrono::steady_clock::now();
    g_ctx = whisper_init_from_file_with_params(path.c_str(), cparams);
    if (g_ctx == nullptr) {
        LOGE("failed to load model from %s", path.c_str());
        return nullptr;
    }
    g_ctx_path = path;
    const auto ms = std::chrono::duration_cast<std::chrono::milliseconds>(
                        std::chrono::steady_clock::now() - t0)
                        .count();
    LOGI("model loaded in %lld ms (multilingual=%d)", static_cast<long long>(ms),
         whisper_is_multilingual(g_ctx));
    return g_ctx;
}

}  // namespace

extern "C" JNIEXPORT jstring JNICALL
Java_com_medev_museme_WhisperNative_transcribe(JNIEnv * env, jobject /*thiz*/,
                                               jstring model_path, jfloatArray pcm,
                                               jstring language, jint threads) {
    try {
        if (model_path == nullptr || pcm == nullptr || language == nullptr) {
            LOGE("transcribe: null argument");
            return nullptr;
        }
        const jsize n_samples = env->GetArrayLength(pcm);
        if (n_samples <= 0) {
            LOGE("transcribe: empty pcm");
            return nullptr;
        }

        const char * path_chars = env->GetStringUTFChars(model_path, nullptr);
        if (path_chars == nullptr) return nullptr;  // exception already pending
        const std::string path(path_chars);
        env->ReleaseStringUTFChars(model_path, path_chars);

        const char * lang_chars = env->GetStringUTFChars(language, nullptr);
        if (lang_chars == nullptr) return nullptr;
        const std::string lang(lang_chars);
        env->ReleaseStringUTFChars(language, lang_chars);

        if (path.empty() || !supported_language(lang)) {
            LOGE("transcribe: bad model path or unsupported language '%s'", lang.c_str());
            return nullptr;
        }

        std::vector<float> samples(static_cast<size_t>(n_samples));
        env->GetFloatArrayRegion(pcm, 0, n_samples, samples.data());
        if (env->ExceptionCheck()) return nullptr;

        int n_threads = static_cast<int>(threads);
        if (n_threads <= 0) n_threads = 4;
        if (n_threads > 8) n_threads = 8;

        std::string result;
        {
            std::lock_guard<std::mutex> lock(g_mutex);
            whisper_context * ctx = context_for_path(path);
            if (ctx == nullptr) return nullptr;

            whisper_full_params params =
                whisper_full_default_params(WHISPER_SAMPLING_GREEDY);
            params.n_threads = n_threads;
            params.translate = false;
            params.no_context = true;       // each utterance stands alone
            params.no_timestamps = true;
            params.single_segment = false;
            params.print_special = false;
            params.print_progress = false;
            params.print_realtime = false;
            params.print_timestamps = false;
            params.language = lang.c_str();  // pinned: en/fr/ar, no auto-detect
            params.detect_language = false;
            params.suppress_blank = true;
            params.suppress_nst = true;      // drop [BLANK_AUDIO]-style tokens
            params.temperature = 0.0f;
            params.temperature_inc = 0.0f;   // no temperature fallback retries
            params.greedy.best_of = 1;

            const auto t0 = std::chrono::steady_clock::now();
            const int rc = whisper_full(ctx, params, samples.data(),
                                        static_cast<int>(samples.size()));
            const auto ms = std::chrono::duration_cast<std::chrono::milliseconds>(
                                std::chrono::steady_clock::now() - t0)
                                .count();
            if (rc != 0) {
                LOGE("whisper_full failed rc=%d", rc);
                return nullptr;
            }
            const int n_segments = whisper_full_n_segments(ctx);
            for (int i = 0; i < n_segments; ++i) {
                const char * text = whisper_full_get_segment_text(ctx, i);
                if (text != nullptr) result += text;
            }
            result = trim(result);
            LOGI("transcribe lang=%s samples=%d threads=%d segments=%d chars=%zu in %lld ms",
                 lang.c_str(), static_cast<int>(samples.size()), n_threads, n_segments,
                 result.size(), static_cast<long long>(ms));
        }
        return env->NewStringUTF(result.c_str());
    } catch (const std::exception & e) {
        LOGE("transcribe: exception: %s", e.what());
        return nullptr;
    } catch (...) {
        LOGE("transcribe: unknown exception");
        return nullptr;
    }
}
