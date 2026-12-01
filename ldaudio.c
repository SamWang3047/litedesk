// LiteDesk 原生音频：WASAPI 共享模式，统一 48kHz / int16。
//
// 系统声音用“进程环回”（Windows 10 2004+）：采集除本程序以外所有程序的声音。
// 因为别人的语音是由本程序播放的，这样它们不会被录进“系统声音”再传回给说话的人（否则会有回声）。
// 麦克风流标记为“通信”类别，Windows 11 会对它做回声消除 / 降噪（设备支持时）。

#define COBJMACROS
#define WIN32_LEAN_AND_MEAN
#ifndef _WIN32_WINNT
#define _WIN32_WINNT 0x0A00
#endif
#include <windows.h>
#include <initguid.h>
#include <mmdeviceapi.h>
#include <audioclient.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include "ldaudio.h"

// ---- audioclientactivationparams.h（MinGW 没有）----
typedef enum { LD_ACTIVATION_TYPE_DEFAULT = 0, LD_ACTIVATION_TYPE_PROCESS_LOOPBACK = 1 } LD_ACTIVATION_TYPE;
typedef enum { LD_LOOPBACK_INCLUDE_TREE = 0, LD_LOOPBACK_EXCLUDE_TREE = 1 } LD_LOOPBACK_MODE;
typedef struct {
    DWORD TargetProcessId;
    LD_LOOPBACK_MODE ProcessLoopbackMode;
} LD_PROCESS_LOOPBACK_PARAMS;
typedef struct {
    LD_ACTIVATION_TYPE ActivationType;
    LD_PROCESS_LOOPBACK_PARAMS ProcessLoopbackParams;
} LD_ACTIVATION_PARAMS;
#define LD_VAD_PROCESS_LOOPBACK L"VAD\\Process_Loopback"
DEFINE_GUID(LD_IID_IAgileObject, 0x94ea2b94, 0xe9cc, 0x49e0, 0xc0, 0xff, 0xee, 0x64, 0xca, 0x8f, 0x5b, 0x90);

struct la_dev {
    IAudioClient *client;
    IAudioCaptureClient *cap;
    IAudioRenderClient *ren;
    HANDLE event;
    int channels;
    UINT32 bufFrames;
    int comInit;
};

#define SAFE_RELEASE(p) do { if (p) { IUnknown_Release((IUnknown *)(p)); (p) = NULL; } } while (0)

static int fail(char *err, int errlen, const char *what, HRESULT hr) {
    snprintf(err, errlen, "%s 失败 (0x%08lx)", what, (unsigned long)hr);
    return -1;
}

static void fmt_s16(WAVEFORMATEX *wf, int ch) {
    memset(wf, 0, sizeof *wf);
    wf->wFormatTag = WAVE_FORMAT_PCM;
    wf->nChannels = (WORD)ch;
    wf->nSamplesPerSec = 48000;
    wf->wBitsPerSample = 16;
    wf->nBlockAlign = (WORD)(2 * ch);
    wf->nAvgBytesPerSec = 48000u * wf->nBlockAlign;
}

// ---------- ActivateAudioInterfaceAsync 的完成回调（C 里手写一个 COM 对象） ----------

typedef struct {
    IActivateAudioInterfaceCompletionHandler iface;
    LONG ref;
    HANDLE done;
} act_handler;

static HRESULT STDMETHODCALLTYPE ah_qi(IActivateAudioInterfaceCompletionHandler *This, REFIID riid, void **ppv) {
    if (IsEqualIID(riid, &IID_IUnknown) || IsEqualIID(riid, &IID_IActivateAudioInterfaceCompletionHandler) ||
        IsEqualIID(riid, &LD_IID_IAgileObject)) {
        *ppv = This;
        InterlockedIncrement(&((act_handler *)This)->ref);
        return S_OK;
    }
    *ppv = NULL;
    return E_NOINTERFACE;
}
static ULONG STDMETHODCALLTYPE ah_addref(IActivateAudioInterfaceCompletionHandler *This) {
    return (ULONG)InterlockedIncrement(&((act_handler *)This)->ref);
}
static ULONG STDMETHODCALLTYPE ah_release(IActivateAudioInterfaceCompletionHandler *This) {
    act_handler *h = (act_handler *)This;
    LONG r = InterlockedDecrement(&h->ref);
    if (r == 0) {
        CloseHandle(h->done);
        free(h);
    }
    return (ULONG)r;
}
static HRESULT STDMETHODCALLTYPE ah_completed(IActivateAudioInterfaceCompletionHandler *This, IActivateAudioInterfaceAsyncOperation *op) {
    (void)op;
    SetEvent(((act_handler *)This)->done);
    return S_OK;
}
static IActivateAudioInterfaceCompletionHandlerVtbl ah_vtbl = {ah_qi, ah_addref, ah_release, ah_completed};

typedef HRESULT(WINAPI *ActivateAsyncFn)(LPCWSTR, REFIID, PROPVARIANT *, IActivateAudioInterfaceCompletionHandler *,
                                         IActivateAudioInterfaceAsyncOperation **);

static HRESULT activate_process_loopback(IAudioClient **out) {
    HMODULE m = LoadLibraryW(L"Mmdevapi.dll");
    if (!m) return E_NOTIMPL;
    ActivateAsyncFn fn = (ActivateAsyncFn)GetProcAddress(m, "ActivateAudioInterfaceAsync");
    if (!fn) return E_NOTIMPL;

    LD_ACTIVATION_PARAMS ap;
    memset(&ap, 0, sizeof ap);
    ap.ActivationType = LD_ACTIVATION_TYPE_PROCESS_LOOPBACK;
    ap.ProcessLoopbackParams.TargetProcessId = GetCurrentProcessId();
    ap.ProcessLoopbackParams.ProcessLoopbackMode = LD_LOOPBACK_EXCLUDE_TREE;
    PROPVARIANT pv;
    PropVariantInit(&pv);
    pv.vt = VT_BLOB;
    pv.blob.cbSize = sizeof ap;
    pv.blob.pBlobData = (BYTE *)&ap;

    act_handler *h = (act_handler *)calloc(1, sizeof *h);
    h->iface.lpVtbl = &ah_vtbl;
    h->ref = 1;
    h->done = CreateEventW(NULL, FALSE, FALSE, NULL);
    IActivateAudioInterfaceAsyncOperation *op = NULL;
    HRESULT hr = fn(LD_VAD_PROCESS_LOOPBACK, &IID_IAudioClient, &pv, &h->iface, &op);
    if (SUCCEEDED(hr)) {
        WaitForSingleObject(h->done, 5000);
        HRESULT ar = E_FAIL;
        IUnknown *unk = NULL;
        hr = IActivateAudioInterfaceAsyncOperation_GetActivateResult(op, &ar, &unk);
        if (SUCCEEDED(hr)) hr = ar;
        if (SUCCEEDED(hr) && unk) hr = IUnknown_QueryInterface(unk, &IID_IAudioClient, (void **)out);
        SAFE_RELEASE(unk);
    }
    SAFE_RELEASE(op);
    h->iface.lpVtbl->Release(&h->iface);
    return hr;
}

static HRESULT default_device(EDataFlow flow, ERole role, IAudioClient **out, int comm) {
    IMMDeviceEnumerator *en = NULL;
    IMMDevice *dev = NULL;
    HRESULT hr = CoCreateInstance(&CLSID_MMDeviceEnumerator, NULL, CLSCTX_ALL, &IID_IMMDeviceEnumerator, (void **)&en);
    if (SUCCEEDED(hr)) hr = IMMDeviceEnumerator_GetDefaultAudioEndpoint(en, flow, role, &dev);
    if (SUCCEEDED(hr)) hr = IMMDevice_Activate(dev, &IID_IAudioClient, CLSCTX_ALL, NULL, (void **)out);
    if (SUCCEEDED(hr) && comm) {
        // 通信类别：让系统对麦克风做回声消除/降噪（Windows 11 “Voice Clarity” 或声卡自带的处理）。
        IAudioClient2 *c2 = NULL;
        if (SUCCEEDED(IAudioClient_QueryInterface(*out, &IID_IAudioClient2, (void **)&c2))) {
            AudioClientProperties p;
            memset(&p, 0, sizeof p);
            p.cbSize = sizeof p;
            p.eCategory = AudioCategory_Communications;
            IAudioClient2_SetClientProperties(c2, &p);
            IAudioClient2_Release(c2);
        }
    }
    SAFE_RELEASE(dev);
    SAFE_RELEASE(en);
    return hr;
}

static int init_stream(la_dev *d, int capture, int loopback, int ch, char *err, int errlen) {
    WAVEFORMATEX wf;
    fmt_s16(&wf, ch);
    DWORD flags = AUDCLNT_STREAMFLAGS_EVENTCALLBACK | AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM | AUDCLNT_STREAMFLAGS_SRC_DEFAULT_QUALITY;
    if (loopback) flags |= AUDCLNT_STREAMFLAGS_LOOPBACK;
    REFERENCE_TIME dur = capture ? 2000000 : 1000000; // 采集 200ms 缓冲，播放 100ms
    HRESULT hr = IAudioClient_Initialize(d->client, AUDCLNT_SHAREMODE_SHARED, flags, dur, 0, &wf, NULL);
    if (FAILED(hr)) return fail(err, errlen, "初始化音频流", hr);
    d->event = CreateEventW(NULL, FALSE, FALSE, NULL);
    if (FAILED(hr = IAudioClient_SetEventHandle(d->client, d->event))) return fail(err, errlen, "SetEventHandle", hr);
    IAudioClient_GetBufferSize(d->client, &d->bufFrames);
    if (capture)
        hr = IAudioClient_GetService(d->client, &IID_IAudioCaptureClient, (void **)&d->cap);
    else
        hr = IAudioClient_GetService(d->client, &IID_IAudioRenderClient, (void **)&d->ren);
    if (FAILED(hr)) return fail(err, errlen, "GetService", hr);
    d->channels = ch;
    if (FAILED(hr = IAudioClient_Start(d->client))) return fail(err, errlen, "启动音频流", hr);
    return 0;
}

static la_dev *new_dev(void) {
    la_dev *d = (la_dev *)calloc(1, sizeof *d);
    d->comInit = SUCCEEDED(CoInitializeEx(NULL, COINIT_MULTITHREADED));
    return d;
}

int la_open_loopback(int exclude_self, int *excluded, la_dev **out, char *err, int errlen) {
    la_dev *d = new_dev();
    *out = NULL;
    *excluded = 0;
    HRESULT hr = E_FAIL;
    if (exclude_self) {
        hr = activate_process_loopback(&d->client);
        if (SUCCEEDED(hr) && init_stream(d, 1, 1, 2, err, errlen) == 0) {
            *excluded = 1;
            *out = d;
            return 0;
        }
        SAFE_RELEASE(d->client);
    }
    // 退回：采集默认播放设备的全部声音
    if (FAILED(hr = default_device(eRender, eConsole, &d->client, 0))) {
        fail(err, errlen, "打开播放设备", hr);
        la_close(d);
        return -1;
    }
    if (init_stream(d, 1, 1, 2, err, errlen) < 0) {
        la_close(d);
        return -1;
    }
    *out = d;
    return 0;
}

int la_open_mic(la_dev **out, char *err, int errlen) {
    la_dev *d = new_dev();
    *out = NULL;
    HRESULT hr = default_device(eCapture, eCommunications, &d->client, 1);
    if (FAILED(hr)) {
        fail(err, errlen, "打开麦克风", hr);
        la_close(d);
        return -1;
    }
    if (init_stream(d, 1, 0, 1, err, errlen) < 0) {
        la_close(d);
        return -1;
    }
    *out = d;
    return 0;
}

int la_open_render(la_dev **out, char *err, int errlen) {
    la_dev *d = new_dev();
    *out = NULL;
    HRESULT hr = default_device(eRender, eConsole, &d->client, 0);
    if (FAILED(hr)) {
        fail(err, errlen, "打开扬声器", hr);
        la_close(d);
        return -1;
    }
    if (init_stream(d, 0, 0, 2, err, errlen) < 0) {
        la_close(d);
        return -1;
    }
    *out = d;
    return 0;
}

int la_read(la_dev *d, int16_t *buf, int max_frames, int timeout_ms) {
    int got = 0;
    for (;;) {
        UINT32 n = 0;
        HRESULT hr = IAudioCaptureClient_GetNextPacketSize(d->cap, &n);
        if (FAILED(hr)) return -1; // 设备被拔掉 / 默认设备变了
        if (n == 0) {
            if (got > 0) return got;
            if (WaitForSingleObject(d->event, (DWORD)timeout_ms) != WAIT_OBJECT_0) return 0;
            continue;
        }
        BYTE *data = NULL;
        UINT32 frames = 0;
        DWORD flags = 0;
        if (FAILED(hr = IAudioCaptureClient_GetBuffer(d->cap, &data, &frames, &flags, NULL, NULL))) return -1;
        int take = (int)frames;
        if (got + take > max_frames) take = max_frames - got; // 缓冲不够时丢掉多出来的部分
        if (take > 0) {
            if (flags & AUDCLNT_BUFFERFLAGS_SILENT)
                memset(buf + (size_t)got * d->channels, 0, (size_t)take * d->channels * 2);
            else
                memcpy(buf + (size_t)got * d->channels, data, (size_t)take * d->channels * 2);
            got += take;
        }
        IAudioCaptureClient_ReleaseBuffer(d->cap, frames);
        if (got >= max_frames) return got;
    }
}

int la_queued(la_dev *d) {
    UINT32 pad = 0;
    if (FAILED(IAudioClient_GetCurrentPadding(d->client, &pad))) return -1;
    return (int)pad;
}

int la_write(la_dev *d, const int16_t *buf, int frames) {
    UINT32 pad = 0;
    if (FAILED(IAudioClient_GetCurrentPadding(d->client, &pad))) return -1;
    int room = (int)d->bufFrames - (int)pad;
    if (frames > room) frames = room;
    if (frames <= 0) return 0;
    BYTE *data = NULL;
    if (FAILED(IAudioRenderClient_GetBuffer(d->ren, (UINT32)frames, &data))) return -1;
    memcpy(data, buf, (size_t)frames * d->channels * 2);
    IAudioRenderClient_ReleaseBuffer(d->ren, (UINT32)frames, 0);
    return frames;
}

void la_close(la_dev *d) {
    if (!d) return;
    if (d->client) IAudioClient_Stop(d->client);
    SAFE_RELEASE(d->cap);
    SAFE_RELEASE(d->ren);
    SAFE_RELEASE(d->client);
    if (d->event) CloseHandle(d->event);
    if (d->comInit) CoUninitialize();
    free(d);
}
