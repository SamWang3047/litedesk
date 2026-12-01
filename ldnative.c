// LiteDesk 原生视频管线：
//   DXGI Desktop Duplication（显存里的桌面图像）
//   → 复制到画布纹理，用 GDI 把光标画上去
//   → D3D11 视频处理器把 BGRA 转成 NV12（全程在 GPU 上）
//   → Media Foundation H.264 编码器（优先硬件：NVIDIA / AMD / Intel；没有就用系统自带的软件编码器）
//
// 相比 ffmpeg 命令行：关键帧随时可要（ICodecAPI ForceKeyFrame）、码率可在线修改，都不用重启；
// 屏幕没变化时不编码、不发包。

#define COBJMACROS
#define WIN32_LEAN_AND_MEAN
#ifndef _WIN32_WINNT
#define _WIN32_WINNT 0x0A00
#endif
#include <windows.h>
#include <initguid.h>
#include <d3d11.h>
#include <d3d10.h>
#include <dxgi1_2.h>
#include <mfapi.h>
#include <mfidl.h>
#include <mftransform.h>
#include <mferror.h>
#include <codecapi.h>
#include <strmif.h>
#include <oleauto.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include "ldnative.h"

// MinGW 的 codecapi.h 在 C 模式下只能拿到 STATIC_ 数值，自己定义 GUID。
#pragma GCC diagnostic ignored "-Wmissing-braces"
static const GUID LD_AVEncCommonMaxBitRate = {STATIC_CODECAPI_AVEncCommonMaxBitRate};
static const GUID LD_AVEncCommonMeanBitRate = {STATIC_CODECAPI_AVEncCommonMeanBitRate};
static const GUID LD_AVEncCommonRateControlMode = {STATIC_CODECAPI_AVEncCommonRateControlMode};
static const GUID LD_AVEncMPVDefaultBPictureCount = {STATIC_CODECAPI_AVEncMPVDefaultBPictureCount};
static const GUID LD_AVEncMPVGOPSize = {STATIC_CODECAPI_AVEncMPVGOPSize};
static const GUID LD_AVEncVideoForceKeyFrame = {STATIC_CODECAPI_AVEncVideoForceKeyFrame};
static const GUID LD_AVLowLatencyMode = {STATIC_CODECAPI_AVLowLatencyMode};

#define NPOOL 8
#define BIND_VIDEO_ENCODER 0x400 // D3D11_BIND_VIDEO_ENCODER（Win10 SDK 才有这个名字）

struct ld_enc {
    int adapter, output;
    ID3D11Device *dev;
    ID3D11DeviceContext *ctx;
    ID3D11VideoDevice *vdev;
    ID3D11VideoContext *vctx;
    IDXGIOutput1 *out1;
    IDXGIOutputDuplication *dup;
    int w, h, ew, eh;
    int maxh; // >0 时把画面缩到这个高度以内（网络带宽不够时）
    LONG ox, oy;

    ID3D11Texture2D *clean;  // 最新桌面图像（不含光标）
    ID3D11Texture2D *canvas; // 桌面 + 光标，送去转码
    ID3D11Texture2D *nv12[NPOOL];
    ID3D11VideoProcessorOutputView *vout[NPOOL];
    ID3D11Texture2D *staging; // 软件编码器需要把 NV12 读回内存
    int poolIdx;
    ID3D11VideoProcessorEnumerator *vpe;
    ID3D11VideoProcessor *vp;
    ID3D11VideoProcessorInputView *vin;

    IMFDXGIDeviceManager *mgr;
    UINT token;
    IMFTransform *mft;
    IMFMediaEventGenerator *gen;
    ICodecAPI *codec;
    int async, d3dInput, providesSamples, hw, rcMode;
    DWORD inId, outId, outBufSize;
    int needInput, awaiting;

    int fps, kbps, profile;
    LONGLONG frameInterval; // 100ns
    volatile LONG reqIDR, reqKbps, reqFps;
    LONGLONG t0, lastFeed, lastChange;
    int haveFrame, dirty, refine, sentAny;

    HCURSOR lastCursor;
    int hotX, hotY;

    BYTE *seqHdr;
    UINT32 seqHdrLen;
    BYTE *buf;
    int cap, len, key;

    int mfStarted, comInit;
    char name[160];
    char err[320];
};

static LONGLONG now100ns(void) {
    static LARGE_INTEGER freq;
    LARGE_INTEGER c;
    if (!freq.QuadPart) QueryPerformanceFrequency(&freq);
    QueryPerformanceCounter(&c);
    return (LONGLONG)((double)c.QuadPart * 10000000.0 / (double)freq.QuadPart);
}

#define SAFE_RELEASE(p) do { if (p) { IUnknown_Release((IUnknown *)(p)); (p) = NULL; } } while (0)

static int fail(ld_enc *e, const char *what, HRESULT hr) {
    snprintf(e->err, sizeof e->err, "%s 失败 (0x%08lx)", what, (unsigned long)hr);
    return -1;
}

static HRESULT set_codec_u32(ICodecAPI *c, const GUID *api, UINT32 v) {
    VARIANT var;
    VariantInit(&var);
    var.vt = VT_UI4;
    var.ulVal = v;
    return ICodecAPI_SetValue(c, api, &var);
}

static HRESULT set_codec_bool(ICodecAPI *c, const GUID *api, BOOL v) {
    VARIANT var;
    VariantInit(&var);
    var.vt = VT_BOOL;
    var.boolVal = v ? VARIANT_TRUE : VARIANT_FALSE;
    return ICodecAPI_SetValue(c, api, &var);
}

// ---------------- D3D11 / DXGI ----------------

static int open_d3d(ld_enc *e) {
    HRESULT hr;
    IDXGIFactory1 *f = NULL;
    IDXGIAdapter1 *a = NULL;
    IDXGIOutput *o = NULL;
    int rc = -1;

    if (FAILED(hr = CreateDXGIFactory1(&IID_IDXGIFactory1, (void **)&f))) { fail(e, "CreateDXGIFactory1", hr); goto done; }
    if (FAILED(hr = IDXGIFactory1_EnumAdapters1(f, e->adapter, &a))) { fail(e, "找显卡", hr); goto done; }
    if (FAILED(hr = IDXGIAdapter1_EnumOutputs(a, e->output, &o))) { fail(e, "找显示器", hr); goto done; }
    if (FAILED(hr = IDXGIOutput_QueryInterface(o, &IID_IDXGIOutput1, (void **)&e->out1))) { fail(e, "IDXGIOutput1", hr); goto done; }
    DXGI_OUTPUT_DESC od;
    IDXGIOutput_GetDesc(o, &od);
    e->ox = od.DesktopCoordinates.left;
    e->oy = od.DesktopCoordinates.top;
    e->w = od.DesktopCoordinates.right - od.DesktopCoordinates.left;
    e->h = od.DesktopCoordinates.bottom - od.DesktopCoordinates.top;
    e->ew = e->w & ~1;
    e->eh = e->h & ~1;
    if (e->maxh > 0 && e->h > e->maxh) { // 缩放由 GPU 视频处理器在转 NV12 时顺便完成
        e->eh = e->maxh & ~1;
        e->ew = (int)((long long)e->w * e->eh / e->h) & ~1;
    }

    D3D_FEATURE_LEVEL fls[] = {D3D_FEATURE_LEVEL_11_1, D3D_FEATURE_LEVEL_11_0, D3D_FEATURE_LEVEL_10_1};
    UINT flags = D3D11_CREATE_DEVICE_BGRA_SUPPORT | D3D11_CREATE_DEVICE_VIDEO_SUPPORT;
    hr = D3D11CreateDevice((IDXGIAdapter *)a, D3D_DRIVER_TYPE_UNKNOWN, NULL, flags, fls, 3, D3D11_SDK_VERSION, &e->dev, NULL, &e->ctx);
    if (hr == E_INVALIDARG) // 老系统不认识 11_1
        hr = D3D11CreateDevice((IDXGIAdapter *)a, D3D_DRIVER_TYPE_UNKNOWN, NULL, flags, fls + 1, 2, D3D11_SDK_VERSION, &e->dev, NULL, &e->ctx);
    if (FAILED(hr)) { fail(e, "D3D11CreateDevice", hr); goto done; }

    // 编码器会在自己的线程里用这个设备，必须打开多线程保护。
    ID3D10Multithread *mt = NULL;
    if (SUCCEEDED(ID3D11Device_QueryInterface(e->dev, &IID_ID3D10Multithread, (void **)&mt))) {
        ID3D10Multithread_SetMultithreadProtected(mt, TRUE);
        ID3D10Multithread_Release(mt);
    }
    if (FAILED(hr = ID3D11Device_QueryInterface(e->dev, &IID_ID3D11VideoDevice, (void **)&e->vdev))) { fail(e, "ID3D11VideoDevice", hr); goto done; }
    if (FAILED(hr = ID3D11DeviceContext_QueryInterface(e->ctx, &IID_ID3D11VideoContext, (void **)&e->vctx))) { fail(e, "ID3D11VideoContext", hr); goto done; }
    rc = 0;
done:
    SAFE_RELEASE(o);
    SAFE_RELEASE(a);
    SAFE_RELEASE(f);
    return rc;
}

static int open_dup(ld_enc *e) {
    HRESULT hr = IDXGIOutput1_DuplicateOutput(e->out1, (IUnknown *)e->dev, &e->dup);
    if (SUCCEEDED(hr)) return 0;
    e->dup = NULL;
    if (hr == E_ACCESSDENIED)
        snprintf(e->err, sizeof e->err, "无法采集屏幕：当前在锁屏或 UAC 安全桌面");
    else if (hr == DXGI_ERROR_NOT_CURRENTLY_AVAILABLE)
        snprintf(e->err, sizeof e->err, "无法采集屏幕：同时采集的程序太多");
    else if (hr == DXGI_ERROR_UNSUPPORTED)
        snprintf(e->err, sizeof e->err, "这台机器不支持桌面复制（远程桌面会话或显卡驱动不支持）");
    else
        fail(e, "DuplicateOutput", hr);
    return -1;
}

static int open_vp(ld_enc *e) {
    HRESULT hr;
    D3D11_TEXTURE2D_DESC td;
    memset(&td, 0, sizeof td);
    td.Width = e->w;
    td.Height = e->h;
    td.MipLevels = 1;
    td.ArraySize = 1;
    td.Format = DXGI_FORMAT_B8G8R8A8_UNORM;
    td.SampleDesc.Count = 1;
    td.Usage = D3D11_USAGE_DEFAULT;
    td.BindFlags = D3D11_BIND_RENDER_TARGET | D3D11_BIND_SHADER_RESOURCE;
    if (FAILED(hr = ID3D11Device_CreateTexture2D(e->dev, &td, NULL, &e->clean))) return fail(e, "创建桌面纹理", hr);
    td.MiscFlags = D3D11_RESOURCE_MISC_GDI_COMPATIBLE; // 用 GDI 画光标
    if (FAILED(hr = ID3D11Device_CreateTexture2D(e->dev, &td, NULL, &e->canvas))) return fail(e, "创建画布纹理", hr);

    td.Width = e->ew;
    td.Height = e->eh;
    td.Format = DXGI_FORMAT_NV12;
    td.MiscFlags = 0;
    td.BindFlags = D3D11_BIND_RENDER_TARGET | BIND_VIDEO_ENCODER;
    for (int i = 0; i < NPOOL; i++) {
        hr = ID3D11Device_CreateTexture2D(e->dev, &td, NULL, &e->nv12[i]);
        if (FAILED(hr) && i == 0 && td.BindFlags != D3D11_BIND_RENDER_TARGET) {
            td.BindFlags = D3D11_BIND_RENDER_TARGET; // 老驱动不认 VIDEO_ENCODER 标志
            hr = ID3D11Device_CreateTexture2D(e->dev, &td, NULL, &e->nv12[i]);
        }
        if (FAILED(hr)) return fail(e, "创建 NV12 纹理", hr);
    }

    D3D11_VIDEO_PROCESSOR_CONTENT_DESC cd;
    memset(&cd, 0, sizeof cd);
    cd.InputFrameFormat = D3D11_VIDEO_FRAME_FORMAT_PROGRESSIVE;
    cd.InputFrameRate.Numerator = e->fps;
    cd.InputFrameRate.Denominator = 1;
    cd.InputWidth = e->w;
    cd.InputHeight = e->h;
    cd.OutputFrameRate = cd.InputFrameRate;
    cd.OutputWidth = e->ew;
    cd.OutputHeight = e->eh;
    cd.Usage = D3D11_VIDEO_USAGE_OPTIMAL_SPEED;
    if (FAILED(hr = ID3D11VideoDevice_CreateVideoProcessorEnumerator(e->vdev, &cd, &e->vpe))) return fail(e, "创建视频处理器枚举器", hr);
    if (FAILED(hr = ID3D11VideoDevice_CreateVideoProcessor(e->vdev, e->vpe, 0, &e->vp))) return fail(e, "创建视频处理器", hr);

    D3D11_VIDEO_PROCESSOR_INPUT_VIEW_DESC ivd;
    memset(&ivd, 0, sizeof ivd);
    ivd.ViewDimension = D3D11_VPIV_DIMENSION_TEXTURE2D;
    if (FAILED(hr = ID3D11VideoDevice_CreateVideoProcessorInputView(e->vdev, (ID3D11Resource *)e->canvas, e->vpe, &ivd, &e->vin)))
        return fail(e, "创建视频处理器输入视图", hr);
    D3D11_VIDEO_PROCESSOR_OUTPUT_VIEW_DESC ovd;
    memset(&ovd, 0, sizeof ovd);
    ovd.ViewDimension = D3D11_VPOV_DIMENSION_TEXTURE2D;
    for (int i = 0; i < NPOOL; i++)
        if (FAILED(hr = ID3D11VideoDevice_CreateVideoProcessorOutputView(e->vdev, (ID3D11Resource *)e->nv12[i], e->vpe, &ovd, &e->vout[i])))
            return fail(e, "创建视频处理器输出视图", hr);

    // 输入：全范围 RGB；输出：BT.709 有限范围 YCbCr（和编码器写进码流的色彩信息一致）。
    D3D11_VIDEO_PROCESSOR_COLOR_SPACE in, out;
    memset(&in, 0, sizeof in);
    memset(&out, 0, sizeof out);
    in.RGB_Range = 0;
    out.YCbCr_Matrix = 1;
    out.Nominal_Range = D3D11_VIDEO_PROCESSOR_NOMINAL_RANGE_16_235;
    ID3D11VideoContext_VideoProcessorSetStreamColorSpace(e->vctx, e->vp, 0, &in);
    ID3D11VideoContext_VideoProcessorSetOutputColorSpace(e->vctx, e->vp, &out);
    ID3D11VideoContext_VideoProcessorSetStreamFrameFormat(e->vctx, e->vp, 0, D3D11_VIDEO_FRAME_FORMAT_PROGRESSIVE);
    ID3D11VideoContext_VideoProcessorSetStreamAutoProcessingMode(e->vctx, e->vp, 0, FALSE);
    return 0;
}

// ---------------- Media Foundation 编码器 ----------------

static int ld_debug = -1;
#define DBG(...) do { if (ld_debug < 0) ld_debug = getenv("LD_DEBUG") != NULL; if (ld_debug) fprintf(stderr, __VA_ARGS__); } while (0)

static void apply_bitrate(ld_enc *e, int kbps) {
    e->kbps = kbps;
    if (!e->codec) return;
    UINT32 mean = e->rcMode == eAVEncCommonRateControlMode_CBR ? (UINT32)kbps * 1000u : (UINT32)kbps * 1000u * 6u / 10u;
    HRESULT h1 = set_codec_u32(e->codec, &LD_AVEncCommonMeanBitRate, mean);
    HRESULT h2 = set_codec_u32(e->codec, &LD_AVEncCommonMaxBitRate, (UINT32)kbps * 1000u);
    DBG("[ld] bitrate %d kbps: mean=0x%08lx max=0x%08lx\n", kbps, (unsigned long)h1, (unsigned long)h2);
}

static int set_types(ld_enc *e, IMFTransform *t) {
    HRESULT hr;
    IMFMediaType *ot = NULL, *it = NULL;
    UINT64 size = ((UINT64)e->ew << 32) | (UINT32)e->eh;
    UINT64 rate = ((UINT64)e->fps << 32) | 1u;
    UINT64 par = ((UINT64)1 << 32) | 1u;

    MFCreateMediaType(&ot);
    IMFMediaType_SetGUID(ot, &MF_MT_MAJOR_TYPE, &MFMediaType_Video);
    IMFMediaType_SetGUID(ot, &MF_MT_SUBTYPE, &MFVideoFormat_H264);
    IMFMediaType_SetUINT32(ot, &MF_MT_AVG_BITRATE, (UINT32)e->kbps * 1000u);
    IMFMediaType_SetUINT64(ot, &MF_MT_FRAME_SIZE, size);
    IMFMediaType_SetUINT64(ot, &MF_MT_FRAME_RATE, rate);
    IMFMediaType_SetUINT64(ot, &MF_MT_PIXEL_ASPECT_RATIO, par);
    IMFMediaType_SetUINT32(ot, &MF_MT_INTERLACE_MODE, MFVideoInterlace_Progressive);
    IMFMediaType_SetUINT32(ot, &MF_MT_MPEG2_PROFILE, (UINT32)e->profile);
    IMFMediaType_SetUINT32(ot, &MF_MT_YUV_MATRIX, MFVideoTransferMatrix_BT709);
    IMFMediaType_SetUINT32(ot, &MF_MT_VIDEO_NOMINAL_RANGE, MFNominalRange_16_235);
    IMFMediaType_SetUINT32(ot, &MF_MT_VIDEO_PRIMARIES, MFVideoPrimaries_BT709);
    IMFMediaType_SetUINT32(ot, &MF_MT_TRANSFER_FUNCTION, MFVideoTransFunc_709);
    hr = IMFTransform_SetOutputType(t, e->outId, ot, 0);
    SAFE_RELEASE(ot);
    if (FAILED(hr)) return fail(e, "设置编码器输出格式", hr);

    MFCreateMediaType(&it);
    IMFMediaType_SetGUID(it, &MF_MT_MAJOR_TYPE, &MFMediaType_Video);
    IMFMediaType_SetGUID(it, &MF_MT_SUBTYPE, &MFVideoFormat_NV12);
    IMFMediaType_SetUINT64(it, &MF_MT_FRAME_SIZE, size);
    IMFMediaType_SetUINT64(it, &MF_MT_FRAME_RATE, rate);
    IMFMediaType_SetUINT64(it, &MF_MT_PIXEL_ASPECT_RATIO, par);
    IMFMediaType_SetUINT32(it, &MF_MT_INTERLACE_MODE, MFVideoInterlace_Progressive);
    IMFMediaType_SetUINT32(it, &MF_MT_YUV_MATRIX, MFVideoTransferMatrix_BT709);
    IMFMediaType_SetUINT32(it, &MF_MT_VIDEO_NOMINAL_RANGE, MFNominalRange_16_235);
    hr = IMFTransform_SetInputType(t, e->inId, it, 0);
    SAFE_RELEASE(it);
    if (FAILED(hr)) return fail(e, "设置编码器输入格式", hr);
    return 0;
}

// try_mft 尝试用一个编码器；失败时清理干净，返回 -1 让调用方试下一个。
static int try_mft(ld_enc *e, IMFActivate *act, int hw) {
    HRESULT hr;
    IMFTransform *t = NULL;
    IMFAttributes *attrs = NULL;
    e->async = e->d3dInput = e->providesSamples = 0;
    e->inId = e->outId = 0;

    if (FAILED(hr = IMFActivate_ActivateObject(act, &IID_IMFTransform, (void **)&t))) return fail(e, "启动编码器", hr);
    WCHAR *wname = NULL;
    UINT32 wl = 0;
    if (SUCCEEDED(IMFActivate_GetAllocatedString(act, &MFT_FRIENDLY_NAME_Attribute, &wname, &wl))) {
        WideCharToMultiByte(CP_UTF8, 0, wname, -1, e->name, sizeof e->name - 1, NULL, NULL);
        CoTaskMemFree(wname);
    }
    if (SUCCEEDED(IMFTransform_GetAttributes(t, &attrs)) && attrs) {
        UINT32 isAsync = 0, d3dAware = 0;
        IMFAttributes_GetUINT32(attrs, &MF_TRANSFORM_ASYNC, &isAsync);
        if (isAsync) {
            IMFAttributes_SetUINT32(attrs, &MF_TRANSFORM_ASYNC_UNLOCK, TRUE);
            e->async = 1;
        }
        IMFAttributes_SetUINT32(attrs, &MF_LOW_LATENCY, TRUE);
        IMFAttributes_GetUINT32(attrs, &MF_SA_D3D11_AWARE, &d3dAware);
        if (d3dAware && SUCCEEDED(IMFTransform_ProcessMessage(t, MFT_MESSAGE_SET_D3D_MANAGER, (ULONG_PTR)e->mgr)))
            e->d3dInput = 1;
        SAFE_RELEASE(attrs);
    }
    if (hw && e->async && !e->d3dInput) {
        // 硬件编码器不接受我们的 D3D 设备（多半是不同显卡上的编码器），换下一个。
        snprintf(e->err, sizeof e->err, "%s 不能使用当前显卡的纹理", e->name);
        goto bad;
    }
    hr = IMFTransform_GetStreamIDs(t, 1, &e->inId, 1, &e->outId);
    if (FAILED(hr)) e->inId = e->outId = 0;

    if (SUCCEEDED(IMFTransform_QueryInterface(t, &IID_ICodecAPI, (void **)&e->codec))) {
        set_codec_bool(e->codec, &LD_AVLowLatencyMode, TRUE);
        // 低延迟 VBR 优先，不支持就退到峰值受限 VBR、再退到 CBR。
        // 实测（NVIDIA MFT）：只有 CBR 能在编码中途真正改码率；低延迟 VBR 基本不理会。
        // 我们只在画面变化时才编码，静止时本来就不出帧，所以 CBR 不会浪费带宽，反而每帧大小稳定、延迟平稳。
        UINT32 modes[] = {eAVEncCommonRateControlMode_CBR, eAVEncCommonRateControlMode_PeakConstrainedVBR, eAVEncCommonRateControlMode_LowDelayVBR};
        const char *rc = getenv("LD_RC"); // 调试用：强制某种码控模式
        if (rc) modes[0] = (UINT32)atoi(rc);
        for (int m = 0; m < 3; m++) {
            HRESULT hm = set_codec_u32(e->codec, &LD_AVEncCommonRateControlMode, modes[m]);
            DBG("[ld] rate control mode %u: 0x%08lx\n", modes[m], (unsigned long)hm);
            if (SUCCEEDED(hm)) {
                e->rcMode = (int)modes[m];
                break;
            }
        }
        HRESULT hl = set_codec_bool(e->codec, &LD_AVLowLatencyMode, TRUE);
        DBG("[ld] low latency: 0x%08lx\n", (unsigned long)hl);
        apply_bitrate(e, e->kbps);
        set_codec_u32(e->codec, &LD_AVEncMPVGOPSize, (UINT32)e->fps * 600u); // 关键帧按需要出，不定期插
        set_codec_u32(e->codec, &LD_AVEncMPVDefaultBPictureCount, 0);
    }
    if (set_types(e, t) < 0) goto bad;

    MFT_OUTPUT_STREAM_INFO si;
    memset(&si, 0, sizeof si);
    IMFTransform_GetOutputStreamInfo(t, e->outId, &si);
    e->providesSamples = (si.dwFlags & (MFT_OUTPUT_STREAM_PROVIDES_SAMPLES | MFT_OUTPUT_STREAM_CAN_PROVIDE_SAMPLES)) != 0;
    e->outBufSize = si.cbSize;
    if (e->async && FAILED(hr = IMFTransform_QueryInterface(t, &IID_IMFMediaEventGenerator, (void **)&e->gen))) {
        fail(e, "编码器事件接口", hr);
        goto bad;
    }
    IMFTransform_ProcessMessage(t, MFT_MESSAGE_COMMAND_FLUSH, 0);
    IMFTransform_ProcessMessage(t, MFT_MESSAGE_NOTIFY_BEGIN_STREAMING, 0);
    IMFTransform_ProcessMessage(t, MFT_MESSAGE_NOTIFY_START_OF_STREAM, 0);
    e->mft = t;
    e->hw = hw;
    e->needInput = e->async ? 0 : 1;
    return 0;
bad:
    SAFE_RELEASE(e->gen);
    SAFE_RELEASE(e->codec);
    if (t) {
        IMFTransform_Release(t);
        IMFActivate_ShutdownObject(act);
    }
    return -1;
}

static int open_mft(ld_enc *e) {
    HRESULT hr;
    if (FAILED(hr = MFCreateDXGIDeviceManager(&e->token, &e->mgr))) return fail(e, "MFCreateDXGIDeviceManager", hr);
    if (FAILED(hr = IMFDXGIDeviceManager_ResetDevice(e->mgr, (IUnknown *)e->dev, e->token))) return fail(e, "ResetDevice", hr);

    MFT_REGISTER_TYPE_INFO inT = {MFMediaType_Video, MFVideoFormat_NV12};
    MFT_REGISTER_TYPE_INFO outT = {MFMediaType_Video, MFVideoFormat_H264};
    UINT32 passes[2] = {MFT_ENUM_FLAG_HARDWARE | MFT_ENUM_FLAG_SORTANDFILTER,
                        MFT_ENUM_FLAG_SYNCMFT | MFT_ENUM_FLAG_LOCALMFT | MFT_ENUM_FLAG_SORTANDFILTER};
    for (int p = 0; p < 2 && !e->mft; p++) {
        IMFActivate **acts = NULL;
        UINT32 n = 0;
        if (FAILED(MFTEnumEx(MFT_CATEGORY_VIDEO_ENCODER, passes[p], &inT, &outT, &acts, &n))) continue;
        for (UINT32 i = 0; i < n; i++) {
            if (!e->mft && try_mft(e, acts[i], p == 0) == 0) {
                // 保留 e->mft
            }
            IMFActivate_Release(acts[i]);
        }
        CoTaskMemFree(acts);
    }
    if (!e->mft) {
        if (!e->err[0]) snprintf(e->err, sizeof e->err, "没有可用的 H.264 编码器");
        return -1;
    }
    e->err[0] = 0;
    if (!e->d3dInput) {
        // 软件编码器：NV12 要读回内存
        D3D11_TEXTURE2D_DESC td;
        ID3D11Texture2D_GetDesc(e->nv12[0], &td);
        td.Usage = D3D11_USAGE_STAGING;
        td.BindFlags = 0;
        td.CPUAccessFlags = D3D11_CPU_ACCESS_READ;
        if (FAILED(hr = ID3D11Device_CreateTexture2D(e->dev, &td, NULL, &e->staging))) return fail(e, "创建读回纹理", hr);
    }
    return 0;
}

// ---------------- 采集 / 合成 / 送编码 ----------------

// capture 返回 1 = 画面或光标有变化，0 = 没变化，-2 = 需要整体重开（分辨率变了等）
static int capture(ld_enc *e, UINT waitMs) {
    HRESULT hr;
    if (!e->dup) {
        if (open_dup(e) < 0) {
            Sleep(waitMs > 200 ? 200 : waitMs);
            return 0;
        }
        DXGI_OUTDUPL_DESC dd;
        IDXGIOutputDuplication_GetDesc(e->dup, &dd);
        if ((int)dd.ModeDesc.Width != e->w || (int)dd.ModeDesc.Height != e->h) {
            snprintf(e->err, sizeof e->err, "显示器分辨率变了");
            return -2;
        }
        e->err[0] = 0;
    }
    DXGI_OUTDUPL_FRAME_INFO fi;
    IDXGIResource *res = NULL;
    hr = IDXGIOutputDuplication_AcquireNextFrame(e->dup, waitMs, &fi, &res);
    if (hr == DXGI_ERROR_WAIT_TIMEOUT) return 0;
    if (FAILED(hr)) {
        // ACCESS_LOST：切到 UAC/锁屏、改分辨率、全屏游戏独占等。释放后下次重建。
        SAFE_RELEASE(e->dup);
        return 0;
    }
    int changed = 0;
    if (fi.LastPresentTime.QuadPart != 0 && res) {
        ID3D11Texture2D *tex = NULL;
        if (SUCCEEDED(IDXGIResource_QueryInterface(res, &IID_ID3D11Texture2D, (void **)&tex))) {
            ID3D11DeviceContext_CopyResource(e->ctx, (ID3D11Resource *)e->clean, (ID3D11Resource *)tex);
            ID3D11Texture2D_Release(tex);
            e->haveFrame = 1;
            changed = 1;
        }
    }
    if (fi.LastMouseUpdateTime.QuadPart != 0) changed = 1;
    SAFE_RELEASE(res);
    IDXGIOutputDuplication_ReleaseFrame(e->dup);
    return changed;
}

static void compose(ld_enc *e) {
    ID3D11DeviceContext_CopyResource(e->ctx, (ID3D11Resource *)e->canvas, (ID3D11Resource *)e->clean);
    CURSORINFO ci;
    ci.cbSize = sizeof ci;
    if (!GetCursorInfo(&ci) || !(ci.flags & CURSOR_SHOWING) || !ci.hCursor) return;
    if (ci.hCursor != e->lastCursor) {
        ICONINFO ii;
        e->hotX = e->hotY = 0;
        if (GetIconInfo(ci.hCursor, &ii)) {
            e->hotX = (int)ii.xHotspot;
            e->hotY = (int)ii.yHotspot;
            if (ii.hbmMask) DeleteObject(ii.hbmMask);
            if (ii.hbmColor) DeleteObject(ii.hbmColor);
        }
        e->lastCursor = ci.hCursor;
    }
    int x = ci.ptScreenPos.x - e->ox - e->hotX, y = ci.ptScreenPos.y - e->oy - e->hotY;
    if (x < -128 || y < -128 || x > e->w || y > e->h) return;
    IDXGISurface1 *s = NULL;
    HDC dc = NULL;
    if (SUCCEEDED(ID3D11Texture2D_QueryInterface(e->canvas, &IID_IDXGISurface1, (void **)&s))) {
        if (SUCCEEDED(IDXGISurface1_GetDC(s, FALSE, &dc))) {
            DrawIconEx(dc, x, y, ci.hCursor, 0, 0, 0, NULL, DI_NORMAL);
            IDXGISurface1_ReleaseDC(s, NULL);
        }
        IDXGISurface1_Release(s);
    }
}

static int submit(ld_enc *e) {
    HRESULT hr;
    int i = e->poolIdx;
    e->poolIdx = (i + 1) % NPOOL;
    D3D11_VIDEO_PROCESSOR_STREAM st;
    memset(&st, 0, sizeof st);
    st.Enable = TRUE;
    st.pInputSurface = e->vin;
    if (FAILED(hr = ID3D11VideoContext_VideoProcessorBlt(e->vctx, e->vp, e->vout[i], 0, 1, &st))) return fail(e, "颜色转换", hr);

    IMFMediaBuffer *mb = NULL;
    DWORD frameLen = (DWORD)e->ew * (DWORD)e->eh * 3 / 2;
    if (e->d3dInput) {
        if (FAILED(hr = MFCreateDXGISurfaceBuffer(&IID_ID3D11Texture2D, (IUnknown *)e->nv12[i], 0, FALSE, &mb))) return fail(e, "MFCreateDXGISurfaceBuffer", hr);
        IMF2DBuffer *b2 = NULL;
        DWORD cl = frameLen;
        if (SUCCEEDED(IMFMediaBuffer_QueryInterface(mb, &IID_IMF2DBuffer, (void **)&b2))) {
            IMF2DBuffer_GetContiguousLength(b2, &cl);
            IMF2DBuffer_Release(b2);
        }
        IMFMediaBuffer_SetCurrentLength(mb, cl);
    } else {
        D3D11_MAPPED_SUBRESOURCE m;
        ID3D11DeviceContext_CopyResource(e->ctx, (ID3D11Resource *)e->staging, (ID3D11Resource *)e->nv12[i]);
        if (FAILED(hr = ID3D11DeviceContext_Map(e->ctx, (ID3D11Resource *)e->staging, 0, D3D11_MAP_READ, 0, &m))) return fail(e, "读回画面", hr);
        BYTE *dst = NULL;
        MFCreateMemoryBuffer(frameLen, &mb);
        IMFMediaBuffer_Lock(mb, &dst, NULL, NULL);
        const BYTE *src = (const BYTE *)m.pData;
        for (int y = 0; y < e->eh; y++) memcpy(dst + (size_t)y * e->ew, src + (size_t)y * m.RowPitch, e->ew);
        const BYTE *uv = src + (size_t)m.RowPitch * e->eh;
        BYTE *duv = dst + (size_t)e->ew * e->eh;
        for (int y = 0; y < e->eh / 2; y++) memcpy(duv + (size_t)y * e->ew, uv + (size_t)y * m.RowPitch, e->ew);
        IMFMediaBuffer_Unlock(mb);
        IMFMediaBuffer_SetCurrentLength(mb, frameLen);
        ID3D11DeviceContext_Unmap(e->ctx, (ID3D11Resource *)e->staging, 0);
    }
    IMFSample *s = NULL;
    MFCreateSample(&s);
    IMFSample_AddBuffer(s, mb);
    IMFSample_SetSampleTime(s, now100ns() - e->t0);
    IMFSample_SetSampleDuration(s, e->frameInterval);
    if (InterlockedExchange(&e->reqIDR, 0) && e->codec)
        set_codec_u32(e->codec, &LD_AVEncVideoForceKeyFrame, 1);
    hr = IMFTransform_ProcessInput(e->mft, e->inId, s, 0);
    IMFSample_Release(s);
    IMFMediaBuffer_Release(mb);
    if (FAILED(hr)) return fail(e, "送入编码器", hr);
    return 0;
}

static int has_sps(const BYTE *p, int n) {
    for (int i = 0; i + 3 < n; i++)
        if (p[i] == 0 && p[i + 1] == 0 && p[i + 2] == 1 && (p[i + 3] & 0x1f) == 7) return 1;
    return 0;
}

// pull 从编码器取一帧输出。返回 1 拿到，0 没有，-1 出错。
static int pull(ld_enc *e) {
    HRESULT hr;
    MFT_OUTPUT_DATA_BUFFER odb;
    memset(&odb, 0, sizeof odb);
    odb.dwStreamID = e->outId;
    IMFSample *own = NULL;
    if (!e->providesSamples) {
        IMFMediaBuffer *mb = NULL;
        DWORD sz = e->outBufSize > 0 ? e->outBufSize : (DWORD)e->ew * e->eh;
        MFCreateSample(&own);
        MFCreateMemoryBuffer(sz, &mb);
        IMFSample_AddBuffer(own, mb);
        IMFMediaBuffer_Release(mb);
        odb.pSample = own;
    }
    DWORD status = 0;
    hr = IMFTransform_ProcessOutput(e->mft, 0, 1, &odb, &status);
    SAFE_RELEASE(odb.pEvents);
    if (hr == MF_E_TRANSFORM_NEED_MORE_INPUT) {
        SAFE_RELEASE(own);
        return 0;
    }
    if (hr == MF_E_TRANSFORM_STREAM_CHANGE) {
        IMFMediaType *t = NULL;
        if (SUCCEEDED(IMFTransform_GetOutputAvailableType(e->mft, e->outId, 0, &t))) {
            IMFTransform_SetOutputType(e->mft, e->outId, t, 0);
            IMFMediaType_Release(t);
        }
        SAFE_RELEASE(own);
        return 0;
    }
    if (FAILED(hr)) {
        SAFE_RELEASE(own);
        return fail(e, "取编码结果", hr);
    }
    IMFSample *s = odb.pSample;
    IMFMediaBuffer *b = NULL;
    BYTE *p = NULL;
    DWORD n = 0;
    int got = 0;
    if (s && SUCCEEDED(IMFSample_ConvertToContiguousBuffer(s, &b)) && SUCCEEDED(IMFMediaBuffer_Lock(b, &p, NULL, &n))) {
        UINT32 key = 0;
        IMFSample_GetUINT32(s, &MFSampleExtension_CleanPoint, &key);
        if (key && !e->seqHdr) {
            IMFMediaType *t = NULL;
            if (SUCCEEDED(IMFTransform_GetOutputCurrentType(e->mft, e->outId, &t))) {
                IMFMediaType_GetAllocatedBlob(t, &MF_MT_MPEG_SEQUENCE_HEADER, &e->seqHdr, &e->seqHdrLen);
                IMFMediaType_Release(t);
            }
        }
        int pre = (key && e->seqHdr && !has_sps(p, (int)n)) ? (int)e->seqHdrLen : 0; // 关键帧前确保带 SPS/PPS
        int need = pre + (int)n;
        if (need > e->cap) {
            e->cap = need * 2;
            e->buf = (BYTE *)realloc(e->buf, e->cap);
        }
        if (pre) memcpy(e->buf, e->seqHdr, pre);
        memcpy(e->buf + pre, p, n);
        e->len = need;
        e->key = key ? 1 : 0;
        IMFMediaBuffer_Unlock(b);
        got = n > 0;
    }
    SAFE_RELEASE(b);
    if (s && s != own) IMFSample_Release(s);
    SAFE_RELEASE(own);
    return got;
}

// ---------------- 对外接口 ----------------

int ld_open(int adapter, int output, int fps, int kbps, int profile, int max_height, ld_enc **out, char *err, int errlen) {
    ld_enc *e = (ld_enc *)calloc(1, sizeof *e);
    *out = NULL;
    e->maxh = max_height;
    e->adapter = adapter;
    e->output = output;
    e->fps = fps > 0 ? fps : 60;
    e->kbps = kbps > 0 ? kbps : 8000;
    e->profile = profile;
    e->frameInterval = 10000000LL / e->fps;
    HRESULT hr = CoInitializeEx(NULL, COINIT_MULTITHREADED);
    e->comInit = SUCCEEDED(hr);
    if (FAILED(hr = MFStartup(MF_VERSION, MFSTARTUP_LITE))) {
        fail(e, "MFStartup", hr);
        goto bad;
    }
    e->mfStarted = 1;
    if (open_d3d(e) < 0 || open_dup(e) < 0 || open_vp(e) < 0 || open_mft(e) < 0) goto bad;
    e->t0 = now100ns();
    e->reqIDR = 1;
    *out = e;
    return 0;
bad:
    snprintf(err, errlen, "%s", e->err[0] ? e->err : "未知错误");
    ld_close(e);
    return -1;
}

int ld_next(ld_enc *e, int timeout_ms, uint8_t **data, int *len, int *keyframe) {
    LONGLONG deadline = now100ns() + (LONGLONG)timeout_ms * 10000;
    for (;;) {
        LONG k = InterlockedExchange(&e->reqKbps, 0);
        if (k > 0) apply_bitrate(e, (int)k);
        LONG f = InterlockedExchange(&e->reqFps, 0);
        if (f > 0) {
            e->fps = (int)f;
            e->frameInterval = 10000000LL / f;
        }

        // 1. 先收编码器的输出/事件
        if (e->async) {
            IMFMediaEvent *ev = NULL;
            // 刚送了一帧：阻塞等编码器回话（输出或要下一帧），延迟最低。
            HRESULT hr = IMFMediaEventGenerator_GetEvent(e->gen, e->awaiting ? 0 : MF_EVENT_FLAG_NO_WAIT, &ev);
            while (SUCCEEDED(hr) && ev) {
                MediaEventType t = 0;
                IMFMediaEvent_GetType(ev, &t);
                IMFMediaEvent_Release(ev);
                ev = NULL;
                if (t == METransformNeedInput) {
                    e->needInput++;
                    e->awaiting = 0;
                } else if (t == METransformHaveOutput) {
                    int r = pull(e);
                    if (r < 0) return -1;
                    if (r > 0) {
                        e->awaiting = 0;
                        *data = e->buf;
                        *len = e->len;
                        *keyframe = e->key;
                        return 1;
                    }
                }
                hr = IMFMediaEventGenerator_GetEvent(e->gen, MF_EVENT_FLAG_NO_WAIT, &ev);
            }
            e->awaiting = 0;
        } else {
            int r = pull(e);
            if (r < 0) return -1;
            if (r > 0) {
                *data = e->buf;
                *len = e->len;
                *keyframe = e->key;
                return 1;
            }
            e->needInput = 1;
        }

        LONGLONG now = now100ns();
        if (now >= deadline) return 0;
        if (e->needInput <= 0) {
            Sleep(1);
            continue;
        }

        // 2. 采集：最多等 8ms，保持对编码器事件的响应
        LONGLONG left = (deadline - now) / 10000;
        int ch = capture(e, (UINT)(left < 8 ? (left < 1 ? 1 : left) : 8));
        if (ch == -2) return -2;
        now = now100ns();
        if (ch > 0) {
            e->dirty = 1;
            e->lastChange = now;
            e->refine = 2;
        }

        // 3. 决定要不要编码这一帧：画面变了 / 有人要关键帧 / 还没发过 / 静止后补两帧把画质养上来
        int want = e->dirty || e->reqIDR || (!e->sentAny && e->haveFrame) ||
                   (e->refine > 0 && now - e->lastChange > 2000000 && now - e->lastFeed > 1500000);
        if (!want || !e->haveFrame || now - e->lastFeed < e->frameInterval) continue;
        if (!e->dirty && !e->reqIDR && e->refine > 0) e->refine--;
        compose(e);
        if (submit(e) < 0) return -1;
        e->dirty = 0;
        e->sentAny = 1;
        e->lastFeed = now;
        if (e->async) {
            e->needInput--;
            e->awaiting = 1;
        }
    }
}

void ld_force_idr(ld_enc *e) { InterlockedExchange(&e->reqIDR, 1); }
void ld_set_bitrate(ld_enc *e, int kbps) { InterlockedExchange(&e->reqKbps, kbps); }
void ld_set_fps(ld_enc *e, int fps) { InterlockedExchange(&e->reqFps, fps); }
const char *ld_name(ld_enc *e) { return e->name; }
const char *ld_error(ld_enc *e) { return e->err; }
void ld_size(ld_enc *e, int *w, int *h) {
    *w = e->ew;
    *h = e->eh;
}

void ld_close(ld_enc *e) {
    if (!e) return;
    if (e->mft) {
        IMFTransform_ProcessMessage(e->mft, MFT_MESSAGE_NOTIFY_END_OF_STREAM, 0);
        IMFTransform_ProcessMessage(e->mft, MFT_MESSAGE_COMMAND_FLUSH, 0);
    }
    SAFE_RELEASE(e->gen);
    SAFE_RELEASE(e->codec);
    SAFE_RELEASE(e->mft);
    SAFE_RELEASE(e->mgr);
    for (int i = 0; i < NPOOL; i++) {
        SAFE_RELEASE(e->vout[i]);
        SAFE_RELEASE(e->nv12[i]);
    }
    SAFE_RELEASE(e->staging);
    SAFE_RELEASE(e->vin);
    SAFE_RELEASE(e->vp);
    SAFE_RELEASE(e->vpe);
    SAFE_RELEASE(e->canvas);
    SAFE_RELEASE(e->clean);
    SAFE_RELEASE(e->dup);
    SAFE_RELEASE(e->out1);
    SAFE_RELEASE(e->vctx);
    SAFE_RELEASE(e->vdev);
    SAFE_RELEASE(e->ctx);
    SAFE_RELEASE(e->dev);
    if (e->seqHdr) CoTaskMemFree(e->seqHdr);
    free(e->buf);
    if (e->mfStarted) MFShutdown();
    if (e->comInit) CoUninitialize();
    free(e);
}
