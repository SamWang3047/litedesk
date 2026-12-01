// 多光标的本机部分，见 ldpointer.h。
#define WIN32_LEAN_AND_MEAN
#ifndef _WIN32_WINNT
#define _WIN32_WINNT 0x0A00
#endif
#include <windows.h>
#include <shellscalingapi.h>
#include <math.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include "ldpointer.h"

#ifndef WDA_EXCLUDEFROMCAPTURE
#define WDA_EXCLUDEFROMCAPTURE 0x00000011
#endif

#define WM_LP_APPLY (WM_APP + 1)
#define NAME_MAX_CH 40

// 箭头外形（96 DPI 下的像素，尖端在原点），和 Windows 默认箭头差不多。
static const float ARROW_X[] = {0.0f, 0.0f, 4.1f, 6.9f, 9.4f, 6.7f, 12.0f};
static const float ARROW_Y[] = {0.0f, 16.5f, 12.7f, 19.0f, 17.9f, 11.8f, 11.8f};
#define ARROW_N 7

typedef struct { // 想要的状态，lp_set 写，界面线程读（cs 保护）
  int visible, x, y;
  uint32_t rgb;
  wchar_t name[NAME_MAX_CH + 1];
  int gen; // 颜色或名字变了就 +1，需要重画
} want_t;

typedef struct { // 已经应用到窗口上的状态，只在界面线程里用
  HWND hwnd;
  int shown, x, y, gen, dpi, hotx, hoty, rendered;
} have_t;

static CRITICAL_SECTION cs;
static want_t want[LP_SLOTS];
static have_t have[LP_SLOTS];
static HWND ctlwnd;
static HINSTANCE inst;
static volatile LONG posted;
static volatile LONG64 lastPhys; // 最近一次物理鼠标输入的 GetTickCount64
static volatile LONG physButtons;
static int overlayOK, wantOverlay, started;
static HANDLE readyEv;
static char startErr[200];

// ---------- 画光标 ----------

typedef struct { float r, g, b, a; } px_t; // 预乘 alpha

static void over(px_t *d, float r, float g, float b, float a) {
  if (a <= 0) return;
  if (a > 1) a = 1;
  d->r = r * a + d->r * (1 - a);
  d->g = g * a + d->g * (1 - a);
  d->b = b * a + d->b * (1 - a);
  d->a = a + d->a * (1 - a);
}

static int in_poly(const float *px, const float *py, int n, float x, float y) {
  int c = 0;
  for (int i = 0, j = n - 1; i < n; j = i++) {
    if (((py[i] > y) != (py[j] > y)) && (x < (px[j] - px[i]) * (y - py[i]) / (py[j] - py[i]) + px[i])) c = !c;
  }
  return c;
}

static float seg_d2(float x, float y, float x1, float y1, float x2, float y2) {
  float dx = x2 - x1, dy = y2 - y1, l2 = dx * dx + dy * dy;
  float t = l2 > 0 ? ((x - x1) * dx + (y - y1) * dy) / l2 : 0;
  if (t < 0) t = 0;
  if (t > 1) t = 1;
  float ex = x1 + t * dx - x, ey = y1 + t * dy - y;
  return ex * ex + ey * ey;
}

static int in_rrect(float x, float y, float rx, float ry, float w, float h, float r) {
  if (x < rx || y < ry || x > rx + w || y > ry + h) return 0;
  float cx = x < rx + r ? rx + r : (x > rx + w - r ? rx + w - r : x);
  float cy = y < ry + r ? ry + r : (y > ry + h - r ? ry + h - r : y);
  float dx = x - cx, dy = y - cy;
  return dx * dx + dy * dy <= r * r;
}

// 三次盒式模糊近似高斯，用来做光晕。
static void blur(float *v, int w, int h, int r) {
  float *tmp = (float *)malloc(sizeof(float) * w * h);
  if (!tmp) return;
  for (int pass = 0; pass < 3; pass++) {
    for (int y = 0; y < h; y++) {
      for (int x = 0; x < w; x++) {
        float s = 0;
        for (int k = -r; k <= r; k++) {
          int xx = x + k;
          if (xx >= 0 && xx < w) s += v[y * w + xx];
        }
        tmp[y * w + x] = s / (2 * r + 1);
      }
    }
    for (int y = 0; y < h; y++) {
      for (int x = 0; x < w; x++) {
        float s = 0;
        for (int k = -r; k <= r; k++) {
          int yy = y + k;
          if (yy >= 0 && yy < h) s += tmp[yy * w + x];
        }
        v[y * w + x] = s / (2 * r + 1);
      }
    }
  }
  free(tmp);
}

static UINT dpi_at(int x, int y) {
  POINT p = {x, y};
  HMONITOR m = MonitorFromPoint(p, MONITOR_DEFAULTTONEAREST);
  UINT dx = 96, dy = 96;
  if (FAILED(GetDpiForMonitor(m, MDT_EFFECTIVE_DPI, &dx, &dy)) || dx == 0) dx = 96;
  return dx;
}

// 画一个光标（发光的彩色箭头 + 名字标签），并用 UpdateLayeredWindow 贴到窗口上。
static void render(have_t *hv, const want_t *w, UINT dpi) {
  float k = dpi / 96.0f, sc = k * 1.15f;
  float ow = 1.4f * k;     // 白色描边宽度
  float sigma = 3.2f * k;  // 光晕半径
  int pad = (int)ceilf(sigma * 3.2f) + 2;
  float r = ((w->rgb >> 16) & 255) / 255.0f, g = ((w->rgb >> 8) & 255) / 255.0f, b = (w->rgb & 255) / 255.0f;

  // 名字的尺寸
  int nlen = (int)wcslen(w->name);
  HDC sdc = GetDC(NULL);
  HDC tdc = CreateCompatibleDC(sdc);
  HFONT font = CreateFontW(-(int)lroundf(12.5f * k), 0, 0, 0, FW_SEMIBOLD, 0, 0, 0, DEFAULT_CHARSET, OUT_DEFAULT_PRECIS,
                           CLIP_DEFAULT_PRECIS, ANTIALIASED_QUALITY, DEFAULT_PITCH, L"Microsoft YaHei UI");
  HGDIOBJ oldFont = SelectObject(tdc, font);
  SIZE ts = {0, 0};
  if (nlen > 0) GetTextExtentPoint32W(tdc, w->name, nlen, &ts);
  float lx = 12.5f * k, ly = 17.5f * k, padx = 7 * k, pady = 1.5f * k;
  float pw = nlen > 0 ? ts.cx + 2 * padx : 0, ph = nlen > 0 ? ts.cy + 2 * pady : 0;

  float aw = 12.0f * sc + ow, ah = 19.0f * sc + ow;
  int W = pad + (int)ceilf(fmaxf(aw, lx + pw)) + pad;
  int H = pad + (int)ceilf(fmaxf(ah, ly + ph)) + pad;
  float ox = (float)pad, oy = (float)pad; // 光标尖端在位图里的位置

  float *fill = (float *)calloc((size_t)W * H, sizeof(float));
  float *line = (float *)calloc((size_t)W * H, sizeof(float));
  float *pill = (float *)calloc((size_t)W * H, sizeof(float));
  px_t *img = (px_t *)calloc((size_t)W * H, sizeof(px_t));
  if (!fill || !line || !pill || !img) goto done;

  float ax[ARROW_N], ay[ARROW_N];
  for (int i = 0; i < ARROW_N; i++) { ax[i] = ox + ARROW_X[i] * sc; ay[i] = oy + ARROW_Y[i] * sc; }
  int x0 = (int)(ox - ow - 2), y0 = (int)(oy - ow - 2), x1 = (int)(ox + aw + 2), y1 = (int)(oy + ah + 2);
  for (int y = y0 < 0 ? 0 : y0; y < H && y <= y1; y++) {
    for (int x = x0 < 0 ? 0 : x0; x < W && x <= x1; x++) {
      int nf = 0, nl = 0;
      for (int sy = 0; sy < 4; sy++) {
        for (int sx = 0; sx < 4; sx++) {
          float fx = x + (sx + 0.5f) / 4, fy = y + (sy + 0.5f) / 4;
          int in = in_poly(ax, ay, ARROW_N, fx, fy);
          if (in) { nf++; nl++; continue; }
          for (int i = 0, j = ARROW_N - 1; i < ARROW_N; j = i++) {
            if (seg_d2(fx, fy, ax[j], ay[j], ax[i], ay[i]) <= ow * ow) { nl++; break; }
          }
        }
      }
      fill[y * W + x] = nf / 16.0f;
      line[y * W + x] = nl / 16.0f;
    }
  }
  if (nlen > 0) {
    float px0 = ox + lx, py0 = oy + ly, rr = ph / 2;
    for (int y = (int)py0; y < H && y <= (int)(py0 + ph) + 1; y++) {
      for (int x = (int)px0; x < W && x <= (int)(px0 + pw) + 1; x++) {
        int n = 0;
        for (int sy = 0; sy < 4; sy++)
          for (int sx = 0; sx < 4; sx++) n += in_rrect(x + (sx + 0.5f) / 4, y + (sy + 0.5f) / 4, px0, py0, pw, ph, rr);
        pill[y * W + x] = n / 16.0f;
      }
    }
  }

  // 光晕：描边模糊后染成用户的颜色
  float *glow = (float *)malloc(sizeof(float) * W * H);
  if (glow) {
    memcpy(glow, line, sizeof(float) * W * H);
    int br = (int)lroundf(sigma * 0.9f);
    blur(glow, W, H, br < 1 ? 1 : br);
    for (int i = 0; i < W * H; i++) {
      float a = glow[i] * 3.0f;
      over(&img[i], r, g, b, (a > 1 ? 1 : a) * 0.95f);
    }
    free(glow);
  }
  for (int i = 0; i < W * H; i++) {
    over(&img[i], 1, 1, 1, line[i]);
    over(&img[i], r, g, b, fill[i]);
    // 标签：用户颜色压暗一点，白字更清楚
    over(&img[i], r * 0.82f, g * 0.82f, b * 0.82f, pill[i]);
  }

  // 名字：用 GDI 画成灰度图，取亮度当覆盖率
  if (nlen > 0 && ts.cx > 0 && ts.cy > 0) {
    BITMAPINFO tbi = {0};
    tbi.bmiHeader.biSize = sizeof(BITMAPINFOHEADER);
    tbi.bmiHeader.biWidth = ts.cx;
    tbi.bmiHeader.biHeight = -ts.cy;
    tbi.bmiHeader.biPlanes = 1;
    tbi.bmiHeader.biBitCount = 32;
    void *tbits = NULL;
    HBITMAP tbmp = CreateDIBSection(tdc, &tbi, DIB_RGB_COLORS, &tbits, NULL, 0);
    if (tbmp && tbits) {
      HGDIOBJ oldBmp = SelectObject(tdc, tbmp);
      memset(tbits, 0, (size_t)ts.cx * ts.cy * 4);
      SetBkMode(tdc, TRANSPARENT);
      SetTextColor(tdc, RGB(255, 255, 255));
      TextOutW(tdc, 0, 0, w->name, nlen);
      GdiFlush();
      int tx0 = (int)lroundf(ox + lx + padx), ty0 = (int)lroundf(oy + ly + pady);
      const uint8_t *tp = (const uint8_t *)tbits;
      for (int y = 0; y < ts.cy; y++) {
        for (int x = 0; x < ts.cx; x++) {
          const uint8_t *q = tp + ((size_t)y * ts.cx + x) * 4;
          int m = q[0] > q[1] ? q[0] : q[1];
          if (q[2] > m) m = q[2];
          int X = tx0 + x, Y = ty0 + y;
          if (m && X >= 0 && X < W && Y >= 0 && Y < H) over(&img[Y * W + X], 1, 1, 1, m / 255.0f);
        }
      }
      SelectObject(tdc, oldBmp);
    }
    if (tbmp) DeleteObject(tbmp);
  }

  // 转成预乘 BGRA，贴到分层窗口
  {
    BITMAPINFO bi = {0};
    bi.bmiHeader.biSize = sizeof(BITMAPINFOHEADER);
    bi.bmiHeader.biWidth = W;
    bi.bmiHeader.biHeight = -H;
    bi.bmiHeader.biPlanes = 1;
    bi.bmiHeader.biBitCount = 32;
    void *bits = NULL;
    HDC mdc = CreateCompatibleDC(sdc);
    HBITMAP bmp = CreateDIBSection(mdc, &bi, DIB_RGB_COLORS, &bits, NULL, 0);
    if (bmp && bits) {
      uint8_t *p = (uint8_t *)bits;
      for (int i = 0; i < W * H; i++) {
        p[i * 4 + 0] = (uint8_t)lroundf(fminf(img[i].b, 1) * 255);
        p[i * 4 + 1] = (uint8_t)lroundf(fminf(img[i].g, 1) * 255);
        p[i * 4 + 2] = (uint8_t)lroundf(fminf(img[i].r, 1) * 255);
        p[i * 4 + 3] = (uint8_t)lroundf(fminf(img[i].a, 1) * 255);
      }
      // 调试：LD_OVERLAY_DUMP=文件路径 时把画好的光标存成 BMP（这个窗口不会出现在截图里，只能这样看效果）
      const char *dump = getenv("LD_OVERLAY_DUMP");
      if (dump && *dump) {
        FILE *f = fopen(dump, "wb");
        if (f) {
          BITMAPFILEHEADER fh = {0};
          BITMAPV4HEADER ih = {0};
          ih.bV4Size = sizeof ih;
          ih.bV4Width = W;
          ih.bV4Height = -H;
          ih.bV4Planes = 1;
          ih.bV4BitCount = 32;
          ih.bV4V4Compression = BI_BITFIELDS;
          ih.bV4RedMask = 0x00FF0000;
          ih.bV4GreenMask = 0x0000FF00;
          ih.bV4BlueMask = 0x000000FF;
          ih.bV4AlphaMask = 0xFF000000;
          fh.bfType = 0x4D42;
          fh.bfOffBits = sizeof fh + sizeof ih;
          fh.bfSize = fh.bfOffBits + (DWORD)W * H * 4;
          fwrite(&fh, sizeof fh, 1, f);
          fwrite(&ih, sizeof ih, 1, f);
          fwrite(p, 4, (size_t)W * H, f);
          fclose(f);
        }
      }
      HGDIOBJ old = SelectObject(mdc, bmp);
      POINT dst = {w->x - pad, w->y - pad}, src = {0, 0};
      SIZE sz = {W, H};
      BLENDFUNCTION bf = {AC_SRC_OVER, 0, 255, AC_SRC_ALPHA};
      if (UpdateLayeredWindow(hv->hwnd, sdc, &dst, &sz, mdc, &src, 0, &bf, ULW_ALPHA)) {
        hv->hotx = pad;
        hv->hoty = pad;
        hv->x = w->x;
        hv->y = w->y;
        hv->gen = w->gen;
        hv->dpi = (int)dpi;
        hv->rendered = 1;
      }
      SelectObject(mdc, old);
    }
    if (bmp) DeleteObject(bmp);
    DeleteDC(mdc);
  }

done:
  free(fill);
  free(line);
  free(pill);
  free(img);
  SelectObject(tdc, oldFont);
  DeleteObject(font);
  DeleteDC(tdc);
  ReleaseDC(NULL, sdc);
}

static HWND make_cursor_window(void) {
  HWND w = CreateWindowExW(WS_EX_LAYERED | WS_EX_TRANSPARENT | WS_EX_TOPMOST | WS_EX_TOOLWINDOW | WS_EX_NOACTIVATE,
                           L"LiteDeskCursor", L"", WS_POPUP, 0, 0, 1, 1, NULL, NULL, inst, NULL);
  if (w && !SetWindowDisplayAffinity(w, WDA_EXCLUDEFROMCAPTURE)) {
    DestroyWindow(w); // 排除不了就不显示，免得它被采进画面、控制端看到两份
    return NULL;
  }
  return w;
}

static void apply(void) {
  want_t snap[LP_SLOTS];
  EnterCriticalSection(&cs);
  memcpy(snap, want, sizeof snap);
  LeaveCriticalSection(&cs);
  for (int i = 0; i < LP_SLOTS; i++) {
    want_t *w = &snap[i];
    have_t *h = &have[i];
    if (!w->visible) {
      if (h->hwnd && h->shown) {
        ShowWindow(h->hwnd, SW_HIDE);
        h->shown = 0;
      }
      continue;
    }
    if (!h->hwnd) {
      h->hwnd = make_cursor_window();
      h->rendered = 0;
      if (!h->hwnd) continue;
    }
    UINT dpi = dpi_at(w->x, w->y);
    if (!h->rendered || h->gen != w->gen || h->dpi != (int)dpi) {
      render(h, w, dpi);
      SetWindowPos(h->hwnd, HWND_TOPMOST, 0, 0, 0, 0, SWP_NOMOVE | SWP_NOSIZE | SWP_NOACTIVATE);
    } else if (h->x != w->x || h->y != w->y || !h->shown) {
      SetWindowPos(h->hwnd, HWND_TOPMOST, w->x - h->hotx, w->y - h->hoty, 0, 0, SWP_NOSIZE | SWP_NOACTIVATE);
      h->x = w->x;
      h->y = w->y;
    }
    if (!h->shown) {
      ShowWindow(h->hwnd, SW_SHOWNOACTIVATE);
      h->shown = 1;
    }
  }
}

// ---------- 本机物理鼠标 ----------

static void on_raw_input(HRAWINPUT hri) {
  RAWINPUT ri;
  UINT sz = sizeof ri;
  if (GetRawInputData(hri, RID_INPUT, &ri, &sz, sizeof(RAWINPUTHEADER)) == (UINT)-1) return;
  if (ri.header.dwType != RIM_TYPEMOUSE || ri.header.hDevice == NULL) return; // hDevice 为空 = SendInput 注入的
  USHORT f = ri.data.mouse.usButtonFlags;
  LONG b = physButtons;
  if (f & RI_MOUSE_LEFT_BUTTON_DOWN) b |= 1;
  if (f & RI_MOUSE_LEFT_BUTTON_UP) b &= ~1;
  if (f & RI_MOUSE_RIGHT_BUTTON_DOWN) b |= 2;
  if (f & RI_MOUSE_RIGHT_BUTTON_UP) b &= ~2;
  if (f & RI_MOUSE_MIDDLE_BUTTON_DOWN) b |= 4;
  if (f & RI_MOUSE_MIDDLE_BUTTON_UP) b &= ~4;
  if (f & RI_MOUSE_BUTTON_4_DOWN) b |= 8;
  if (f & RI_MOUSE_BUTTON_4_UP) b &= ~8;
  if (f & RI_MOUSE_BUTTON_5_DOWN) b |= 16;
  if (f & RI_MOUSE_BUTTON_5_UP) b &= ~16;
  InterlockedExchange(&physButtons, b);
  if (f || ri.data.mouse.lLastX || ri.data.mouse.lLastY) InterlockedExchange64(&lastPhys, (LONG64)GetTickCount64());
}

static LRESULT CALLBACK ctl_proc(HWND hwnd, UINT msg, WPARAM wp, LPARAM lp) {
  switch (msg) {
  case WM_INPUT:
    on_raw_input((HRAWINPUT)lp);
    break; // 还要交给 DefWindowProc 清理
  case WM_LP_APPLY:
    InterlockedExchange(&posted, 0);
    apply();
    return 0;
  }
  return DefWindowProcW(hwnd, msg, wp, lp);
}

static DWORD WINAPI lp_thread(LPVOID arg) {
  (void)arg;
  // 用物理像素坐标（和采屏、SendInput 一致）
  typedef BOOL(WINAPI * setctx_t)(HANDLE);
  setctx_t setctx = (setctx_t)(void *)GetProcAddress(GetModuleHandleW(L"user32.dll"), "SetThreadDpiAwarenessContext");
  if (setctx) setctx((HANDLE)-4); // DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2

  inst = GetModuleHandleW(NULL);
  WNDCLASSEXW wc = {sizeof wc};
  wc.lpfnWndProc = ctl_proc;
  wc.hInstance = inst;
  wc.lpszClassName = L"LiteDeskPointerCtl";
  RegisterClassExW(&wc);
  WNDCLASSEXW oc = {sizeof oc};
  oc.lpfnWndProc = DefWindowProcW;
  oc.hInstance = inst;
  oc.lpszClassName = L"LiteDeskCursor";
  RegisterClassExW(&oc);

  ctlwnd = CreateWindowExW(WS_EX_TOOLWINDOW, L"LiteDeskPointerCtl", L"", WS_POPUP, 0, 0, 0, 0, NULL, NULL, inst, NULL);
  if (!ctlwnd) {
    snprintf(startErr, sizeof startErr, "CreateWindow 失败 (%lu)", GetLastError());
    SetEvent(readyEv);
    return 1;
  }
  RAWINPUTDEVICE rid = {0x01, 0x02, RIDEV_INPUTSINK, ctlwnd}; // 通用桌面 / 鼠标，后台也接收
  if (!RegisterRawInputDevices(&rid, 1, sizeof rid)) {
    snprintf(startErr, sizeof startErr, "RegisterRawInputDevices 失败 (%lu)", GetLastError());
    DestroyWindow(ctlwnd);
    SetEvent(readyEv);
    return 1;
  }
  if (wantOverlay) {
    HWND probe = make_cursor_window();
    overlayOK = probe != NULL;
    if (probe) DestroyWindow(probe);
  }
  started = 1;
  SetEvent(readyEv);

  MSG m;
  while (GetMessageW(&m, NULL, 0, 0) > 0) {
    TranslateMessage(&m);
    DispatchMessageW(&m);
  }
  return 0;
}

int lp_start(int overlay, char *err, int errlen) {
  if (started) return 0;
  InitializeCriticalSection(&cs);
  wantOverlay = overlay;
  readyEv = CreateEventW(NULL, TRUE, FALSE, NULL);
  HANDLE t = CreateThread(NULL, 0, lp_thread, NULL, 0, NULL);
  if (!t) {
    snprintf(err, errlen, "CreateThread 失败 (%lu)", GetLastError());
    return -1;
  }
  WaitForSingleObject(readyEv, 5000);
  CloseHandle(t);
  if (!started) {
    snprintf(err, errlen, "%s", startErr[0] ? startErr : "启动超时");
    return -1;
  }
  return 0;
}

int lp_overlay_ok(void) { return overlayOK; }

void lp_host_input(int64_t *idle_ms, int *buttons) {
  LONG64 t = lastPhys;
  *idle_ms = t ? (int64_t)(GetTickCount64() - (ULONGLONG)t) : (int64_t)1 << 40;
  LONG b = physButtons;
  // 兜底：万一漏掉了松开事件，以系统当前的按键状态为准（只清不设）
  static const int vks[5] = {VK_LBUTTON, VK_RBUTTON, VK_MBUTTON, VK_XBUTTON1, VK_XBUTTON2};
  for (int i = 0; i < 5; i++) {
    if ((b & (1 << i)) && !(GetAsyncKeyState(vks[i]) & 0x8000)) b &= ~(1 << i);
  }
  if (b != physButtons) InterlockedExchange(&physButtons, b);
  *buttons = (int)b;
}

void lp_set(int slot, int visible, int x, int y, uint32_t rgb, const uint16_t *name, int len) {
  if (!started || !overlayOK || slot < 0 || slot >= LP_SLOTS) return;
  EnterCriticalSection(&cs);
  want_t *w = &want[slot];
  w->visible = visible;
  w->x = x;
  w->y = y;
  if (w->rgb != rgb) {
    w->rgb = rgb;
    w->gen++;
  }
  if (name) {
    if (len > NAME_MAX_CH) len = NAME_MAX_CH;
    if (len < 0) len = 0;
    if ((int)wcslen(w->name) != len || memcmp(w->name, name, sizeof(wchar_t) * len) != 0) {
      memcpy(w->name, name, sizeof(wchar_t) * len);
      w->name[len] = 0;
      w->gen++;
    }
  }
  LeaveCriticalSection(&cs);
  if (InterlockedCompareExchange(&posted, 1, 0) == 0) PostMessageW(ctlwnd, WM_LP_APPLY, 0, 0);
}
