'use strict';
/* global LD */

const $ = (id) => document.getElementById(id);
const params = new URLSearchParams(location.search);
const isMac = /Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent);

const S = {
  ws: null, pc: null, ctl: null, mouse: null,
  connected: false, ended: false, allowed: true, controlOn: true, info: null, peers: [], you: 0,
  micTr: null, micTrack: null, micOn: false, speakerOn: true, audioEls: [], hostMic: false,
  pressed: new Set(), buttons: new Set(),
  statsTimer: 0, prev: null, barTimer: 0, pasteTimer: 0,
  cursors: new Map(), curSeq: -1, myColor: '',
  // 断线自动重连：rejoin 是被控端发来的一次性票据（凭票免确认）
  rejoin: '', reconnecting: false, retries: 0, retryTimer: 0, discTimer: 0,
};

const MAX_RETRIES = 6;

// 刷新页面后自动连回去：离开页面时把密钥和重连票据暂存到 sessionStorage（只属于这个标签页，
// 下次打开读出来马上删掉），1 分钟内回来就凭票重连，不用再输密钥，对方也不用再点同意。
const RESUME_KEY = 'ld-resume';
const RESUME_MS = 60 * 1000; // 和被控端的 rejoinGrace 一致

function saveResume() {
  if (!S.rejoin || !(S.reconnecting || (S.connected && !S.ended))) return;
  try {
    sessionStorage.setItem(RESUME_KEY, JSON.stringify({
      key: $('key').value, name: $('name').value, rejoin: S.rejoin, at: Date.now(),
    }));
  } catch (e) { /* 隐私模式等 */ }
}

function takeResume() {
  let r = null;
  try {
    r = JSON.parse(sessionStorage.getItem(RESUME_KEY) || 'null');
    sessionStorage.removeItem(RESUME_KEY);
  } catch (e) { return null; }
  if (!r || !r.key || !r.rejoin || !(Date.now() - r.at < RESUME_MS)) return null;
  return r;
}

const DENY = {
  auth: '密码错误。', locked: '密码错误次数过多，对方已暂时锁定，请 5 分钟后再试。',
  busy: '对方正在处理其他连接，请稍后再试。', full: '这台电脑的连接人数已满（最多 5 人）。',
  rejected: '对方拒绝了你的连接请求。', error: '对方建立会话时出错。',
};
const SIGERR = {
  offline: '设备不在线：请确认密钥没输错，以及对方的 LiteDesk 正在运行。', busy: '对方连接请求太多，请稍后再试。',
  'host-left': '对方已下线。',
};

// ---------- 连接表单 ----------

function setStatus(text, err) {
  const el = $('status');
  el.textContent = text || '';
  el.classList.toggle('err', !!err);
}

function serverBase() {
  const s = params.get('server');
  if (s) return s.replace(/^http/i, 'ws').replace(/\/+$/, '');
  if (location.protocol === 'file:') return null;
  return (location.protocol === 'https:' ? 'wss://' : 'ws://') + location.host;
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const normPw = (s) => s.toUpperCase().replace(/[\s-]+/g, '');

// 连接密钥 = 设备 ID + 密码，例如 482913-K7QM9-XTR2B：第一个连字符前是 ID，后面是密码。
// 不带连字符时按“前 6 位数字是 ID、后面是密码”解析。
function parseKey(raw) {
  const k = (raw || '').trim().toUpperCase().replace(/\s+/g, '-').replace(/-+/g, '-');
  let m = /^(\d{6,12})-(.+)$/.exec(k);
  if (!m) m = /^(\d{6})([0-9A-Z]{8,})$/.exec(k);
  if (!m) return null;
  const pw = normPw(m[2]);
  return pw.length >= 8 ? { id: m[1], pw } : null;
}

async function init() {
  try { $('name').value = localStorage.getItem('ld-name') || ''; } catch (e) { /* 隐私模式等 */ }
  const hash = new URLSearchParams(location.hash.slice(1));
  if (hash.get('id')) $('key').value = hash.get('id').replace(/\D/g, '') + '-';
  if (serverBase() && !params.get('server')) {
    try {
      const r = await fetch('/api/info', { cache: 'no-store' });
      const info = await r.json();
      if (info.lanHostId && !$('key').value) $('key').value = info.lanHostId + '-';
    } catch (e) { /* 不是 LiteDesk 服务器直接提供的页面 */ }
  }
  $('key').focus();
  $('form').addEventListener('submit', (e) => {
    e.preventDefault();
    clearTimeout(S.retryTimer);
    Object.assign(S, { rejoin: '', reconnecting: false, retries: 0 });
    connect();
  });
  window.addEventListener('pagehide', saveResume);
  const resume = takeResume();
  if (params.get('probe')) startProbe();
  else if (resume) {
    $('key').value = resume.key;
    if (resume.name) $('name').value = resume.name;
    Object.assign(S, { rejoin: resume.rejoin, reconnecting: true, retries: 0 });
    connect();
  }
}

// fail：结束这次连接并回到输入密钥的页面。retryable=false 表示不该自动重试（密码错、被拒绝、主动断开）。
function fail(msg, retryable = true) {
  if (S.ended) return;
  if (retryable && S.reconnecting && S.retries < MAX_RETRIES) { retryLater(); return; }
  Object.assign(S, { reconnecting: false, retries: 0 });
  clearTimeout(S.retryTimer);
  clearTimeout(S.discTimer);
  S.ended = true;
  stopStats();
  try { S.ws && S.ws.close(); } catch (e) { /* ignore */ }
  try { S.pc && S.pc.close(); } catch (e) { /* ignore */ }
  stopAudio();
  clearCursors();
  $('view').hidden = true;
  $('connect').hidden = false;
  if (document.fullscreenElement) document.exitFullscreen().catch(() => {});
  $('go').disabled = false;
  setStatus(msg, true);
}

// 已经连上过的连接断了：保留画面，过一会儿自动重连（凭票据免确认）。
function autoReconnect(msg) {
  if (S.ended) return;
  if (!S.rejoin) { fail(msg); return; }
  S.reconnecting = true;
  S.connected = false;
  stopStats();
  releaseAll();
  retryLater();
}

function retryLater() {
  S.ended = true; // 让这一次连接的回调都失效
  clearTimeout(S.discTimer);
  try { S.ws && S.ws.close(); } catch (e) { /* ignore */ }
  const pc = S.pc;
  S.pc = null;
  try { pc && pc.close(); } catch (e) { /* ignore */ }
  S.retries++;
  const delay = Math.min(1000 * S.retries, 5000);
  toast(`连接断了，正在自动重连（第 ${S.retries}/${MAX_RETRIES} 次）…`, delay + 8000);
  clearTimeout(S.retryTimer);
  S.retryTimer = setTimeout(connect, delay);
}

async function connect() {
  const parsed = parseKey($('key').value);
  const name = $('name').value.trim().slice(0, 40);
  if (!parsed) { setStatus('密钥格式不对：应该像 482913-K7QM9-XTR2B 这样', true); return; }
  const { id, pw } = parsed;
  const base = serverBase();
  if (!base) { setStatus('本地打开时需要在地址后加 ?server=https://你的服务器', true); return; }
  try { localStorage.setItem('ld-name', name); } catch (e) { /* ignore */ }

  stopAudio();
  clearCursors();
  Object.assign(S, { connected: false, ended: false, pc: null, ctl: null, mouse: null, info: null,
    allowed: true, controlOn: true, peers: [], you: 0, micTr: null, micOn: false, hostMic: false });
  $('go').disabled = true;
  setStatus('正在连接…');

  let key = null, nonceH = '', nonceV = '';
  const ws = new WebSocket(base + '/ws?role=viewer&id=' + encodeURIComponent(id));
  S.ws = ws;
  ws.onerror = () => {};
  ws.onclose = () => { if (S.ws === ws && !S.connected) fail(S.pc ? '握手过程中与服务器断开了。' : '连不上服务器。'); };
  ws.onmessage = async (ev) => {
    if (S.ws !== ws) return;
    let m;
    try { m = JSON.parse(ev.data); } catch (e) { return; }
    try {
      if (m.type === 'hello') {
        setStatus('正在验证密码…');
        await sleep(30); // 让状态先画出来，PBKDF2 会占用主线程一小会儿
        nonceH = m.nonce;
        key = LD.pbkdf2(LD.utf8(pw), LD.utf8('litedesk-v1|' + id), m.iter, 32);
        nonceV = LD.b64(LD.randomBytes(32));
        if (m.v >= 2) {
          // 先证明知道密钥，被控端才会给中继（TURN）凭据；手机 4G 等网络要靠中继才连得上。
          ws.send(JSON.stringify({ type: 'auth', nonce: nonceV, name, mac: LD.b64(LD.macFields(key, ['auth', nonceH, nonceV, name])) }));
          return;
        }
        const sdp = await createOffer(Array.isArray(m.ice) ? m.ice : []);
        const mac = LD.b64(LD.macFields(key, ['offer', nonceH, nonceV, name, sdp]));
        ws.send(JSON.stringify({ type: 'offer', sdp, nonce: nonceV, name, mac }));
        setStatus('已发送连接请求…');
      } else if (m.type === 'ice') {
        setStatus('正在建立连接…');
        const sdp = await createOffer(Array.isArray(m.iceServers) ? m.iceServers : []);
        const mac = LD.b64(LD.macFields(key, ['offer', nonceH, nonceV, name, sdp]));
        ws.send(JSON.stringify({ type: 'offer', sdp, nonce: nonceV, name, mac, rejoin: S.rejoin || undefined }));
        setStatus('已发送连接请求…');
      } else if (m.type === 'waiting') {
        setStatus('密码正确，等待对方在电脑上点“是”…');
      } else if (m.type === 'answer') {
        // 校验被控端也知道密码：保证 answer（含对方 DTLS 指纹）没被中间人替换。
        if (!LD.verifyMac(key, m.mac, ['answer', nonceH, nonceV, m.sdp])) {
          fail('被控端身份校验失败：握手内容被篡改（可能有中间人攻击），已中止连接。', false);
          return;
        }
        setStatus('正在建立加密通道…');
        await S.pc.setRemoteDescription({ type: 'answer', sdp: m.sdp });
      } else if (m.type === 'denied') {
        fail(DENY[m.reason] || '连接被拒绝。', m.reason === 'busy' || m.reason === 'full' || m.reason === 'error');
      } else if (m.type === 'error') {
        fail(SIGERR[m.code] || ('服务器错误：' + m.code));
      }
    } catch (e) {
      fail('连接出错：' + (e && e.message ? e.message : e));
    }
  };
}

function waitIce(pc, ms) {
  return new Promise((resolve) => {
    if (pc.iceGatheringState === 'complete') { resolve(); return; }
    const t = setTimeout(resolve, ms);
    pc.addEventListener('icegatheringstatechange', () => {
      if (pc.iceGatheringState === 'complete') { clearTimeout(t); resolve(); }
    });
  });
}

// H.264 profile 偏好：High > Main > Constrained Baseline > Baseline（同码率下 High 文字更清楚）。
function h264Rank(c) {
  const m = /profile-level-id=([0-9a-f]{2})([0-9a-f]{2})/i.exec(c.sdpFmtpLine || '');
  if (!m) return 9;
  const p = m[1].toLowerCase(), iop = m[2].toLowerCase();
  if (p === '64' && iop === '00') return 0;
  if (p === '4d') return 1;
  if (p === '42' && iop === 'e0') return 2;
  if (p === '42') return 3;
  return 8;
}

async function createOffer(iceServers) {
  // ?relay=1：强制只走 TURN 中继（排查网络问题用）
  const pc = new RTCPeerConnection({ iceServers, bundlePolicy: 'max-bundle', iceTransportPolicy: params.get('relay') ? 'relay' : 'all' });
  S.pc = pc;
  const tr = pc.addTransceiver('video', { direction: 'recvonly' });
  // 声音：一个双向音频（下行被控电脑的声音，上行你的麦克风，开麦前不发），再加 5 个只收的语音位（其他人的声音）。
  S.micTr = pc.addTransceiver('audio', { direction: 'sendrecv' });
  for (let i = 0; i < 5; i++) pc.addTransceiver('audio', { direction: 'recvonly' });
  try {
    const caps = RTCRtpReceiver.getCapabilities('video').codecs;
    const h264 = caps.filter((c) => /h264/i.test(c.mimeType) && /packetization-mode=1/.test(c.sdpFmtpLine || ''))
      .sort((a, b) => h264Rank(a) - h264Rank(b));
    const rtx = caps.filter((c) => /rtx/i.test(c.mimeType));
    if (h264.length && tr.setCodecPreferences) tr.setCodecPreferences(h264.concat(rtx));
  } catch (e) { /* 老浏览器：用默认顺序 */ }

  S.ctl = pc.createDataChannel('ctl', { ordered: true });
  S.mouse = pc.createDataChannel('mouse', { ordered: false, maxRetransmits: 0 });
  S.ctl.onmessage = (e) => onCtl(e.data);
  S.mouse.onmessage = (e) => onMouseMsg(e.data);

  pc.ontrack = (e) => {
    if (e.track.kind === 'audio') {
      const a = new Audio();
      a.autoplay = true;
      a.srcObject = new MediaStream([e.track]);
      a.muted = !S.speakerOn;
      a.play().catch(() => {});
      S.audioEls.push(a);
      return;
    }
    const v = $('video');
    v.srcObject = e.streams && e.streams[0] ? e.streams[0] : new MediaStream([e.track]);
    // 接收端尽量不缓冲：远程桌面要的是跟手，不是平滑。
    try { e.receiver.jitterBufferTarget = 0; } catch (err) { /* ignore */ }
    try { e.receiver.playoutDelayHint = 0; } catch (err) { /* ignore */ }
  };
  pc.onconnectionstatechange = () => {
    if (S.pc !== pc) return;
    const st = pc.connectionState;
    if (st === 'connected') { clearTimeout(S.discTimer); onConnected(); }
    else if (st === 'failed') {
      if (S.connected) autoReconnect('连接断开了。');
      else fail('连接失败：双方网络无法直连（可能需要配置 TURN 中继）。');
    } else if (st === 'disconnected') {
      toast('网络不稳定，正在尝试恢复…', 4000);
      // 浏览器会先自己换备用路径；10 秒还没恢复就重新连
      clearTimeout(S.discTimer);
      S.discTimer = setTimeout(() => { if (S.pc === pc && pc.connectionState !== 'connected') autoReconnect('连接断开了。'); }, 10000);
    } else if (st === 'closed') fail('连接已关闭。', false);
  };

  const offer = await pc.createOffer();
  await pc.setLocalDescription({ type: 'offer', sdp: opusStereo(offer.sdp) });
  await waitIce(pc, 2500);
  return pc.localDescription.sdp;
}

// 告诉对方我们能收立体声（被控电脑的声音是双声道的）。
function opusStereo(sdp) {
  const m = /a=rtpmap:(\d+) opus\/48000\/2/i.exec(sdp);
  if (!m) return sdp;
  return sdp.replace(new RegExp(`a=fmtp:${m[1]} ([^\r\n]*)`, 'g'),
    (line, p) => (p.includes('stereo=1') ? line : `a=fmtp:${m[1]} ${p};stereo=1;sprop-stereo=1`));
}

// ---------- 声音 ----------

const micUsable = () => params.get('fakemic') || (window.isSecureContext && navigator.mediaDevices && navigator.mediaDevices.getUserMedia);

async function getMic() {
  if (params.get('fakemic')) { // 测试用：440Hz 正弦波代替麦克风
    const ctx = new AudioContext();
    const o = ctx.createOscillator();
    const d = ctx.createMediaStreamDestination();
    const g = ctx.createGain();
    o.frequency.value = 440;
    g.gain.value = 0.03; // 很轻，避免测试时吵到人
    o.connect(g);
    g.connect(d);
    o.start();
    return d.stream.getAudioTracks()[0];
  }
  const st = await navigator.mediaDevices.getUserMedia({ audio: { echoCancellation: true, noiseSuppression: true, autoGainControl: true } });
  return st.getAudioTracks()[0];
}

async function toggleMic() {
  if (!S.micTr) return;
  if (S.micOn) {
    await S.micTr.sender.replaceTrack(null).catch(() => {});
    if (S.micTrack) S.micTrack.stop();
    S.micTrack = null;
    S.micOn = false;
  } else {
    try {
      S.micTrack = await getMic();
      await S.micTr.sender.replaceTrack(S.micTrack);
      S.micOn = true;
    } catch (e) {
      toast('打不开麦克风：' + (e && e.message ? e.message : e), 4000);
    }
  }
  send(S.ctl, { t: 'mic', on: S.micOn });
  updateAudioUI();
  $('video').focus();
}

function toggleSpeaker() {
  S.speakerOn = !S.speakerOn;
  for (const a of S.audioEls) a.muted = !S.speakerOn;
  updateAudioUI();
  $('video').focus();
}

function updateAudioUI() {
  const m = $('btnMic');
  m.disabled = !micUsable();
  m.title = m.disabled ? '麦克风需要 https 页面（通过公网网址打开时可用）' : '开/关你的麦克风（所有人都能听到）';
  m.classList.toggle('on', S.micOn);
  m.textContent = S.micOn ? '麦克风：开' : '麦克风：关';
  const k = $('btnSpk');
  k.classList.toggle('on', S.speakerOn);
  k.textContent = S.speakerOn ? '声音：开' : '声音：关';
}

function stopAudio() {
  if (S.micTrack) S.micTrack.stop();
  S.micTrack = null;
  S.micOn = false;
  for (const a of S.audioEls) { a.pause(); a.srcObject = null; }
  S.audioEls = [];
}

// ---------- 会话界面 ----------

function onConnected() {
  if (S.connected) return;
  S.connected = true;
  if (S.reconnecting) toast('已重新连上', 2500);
  Object.assign(S, { reconnecting: false, retries: 0 });
  try { S.ws.close(); } catch (e) { /* ignore */ }
  $('connect').hidden = true;
  $('view').hidden = false;
  setStatus('');
  $('go').disabled = false;
  $('video').focus();
  showBar();
  startStats();
}

function onCtl(data) {
  let m;
  try { m = JSON.parse(data); } catch (e) { return; }
  if (m.t === 'info') {
    const wasAllowed = S.allowed;
    S.info = Object.assign(S.info || {}, m);
    S.allowed = !!m.allowed;
    S.controlOn = !!m.controlOn;
    S.you = m.num || S.you;
    if (m.rejoin) S.rejoin = m.rejoin;
    if (m.tier) $('selQ').value = m.tier;
    updateControlUI();
    if (wasAllowed && !S.allowed) { releaseAll(); toast('对方收回了你的操作权限，现在只能观看', 4000); }
    else if (!wasAllowed && S.allowed) toast('对方允许你操作了', 3000);
  } else if (m.t === 'video') {
    S.info = Object.assign(S.info || {}, { kbps: m.kbps, fps: m.fps, auto: m.auto });
  } else if (m.t === 'peers' && Array.isArray(m.list)) {
    S.peers = m.list;
    S.hostMic = !!m.hostMic;
    S.you = m.you || S.you;
    renderPeers();
    updateMyCursor();
    syncCursorNames();
  } else if (m.t === 'clip' && typeof m.text === 'string') {
    receiveClipboard(m.text);
  } else if (m.t === 'bye') { // 被控端把你断开了：不再自动重连
    S.rejoin = '';
    releaseAll();
    fail('对方断开了你的连接。', false);
  } else if (m.t === 'hint') {
    if (m.k === 'host') toast('对方本人正在用鼠标：你的点击照常生效，只是不会把他的指针拉走（这时看不到悬停效果）', 5000);
    else if (m.k === 'busy') toast('有人正在拖动或按着鼠标，这次点击没生效，稍后再点', 2500);
  }
}

function receiveClipboard(text) {
  const done = () => toast('已复制对方剪贴板的内容', 1800);
  if (navigator.clipboard && window.isSecureContext) {
    navigator.clipboard.writeText(text).then(done, () => offerClipCopy(text));
  } else {
    offerClipCopy(text);
  }
}

// 非 https 页面不能静默写剪贴板，给个按钮，点一下就复制（需要用户手势）。
function offerClipCopy(text) {
  const preview = text.length > 24 ? text.slice(0, 24) + '…' : text;
  toast('对方复制了：' + preview.replace(/\s+/g, ' '), 8000, '复制到本机', () => {
    const ta = $('clipHolder');
    ta.value = text;
    ta.select();
    let ok = false;
    try { ok = document.execCommand('copy'); } catch (e) { /* ignore */ }
    ta.value = '';
    $('video').focus();
    toast(ok ? '已复制' : '复制失败', 1500);
  });
}

function send(ch, obj) {
  if (ch && ch.readyState === 'open') ch.send(JSON.stringify(obj));
}

const canControl = () => S.connected && S.allowed && S.controlOn;

function updateControlUI() {
  const b = $('btnCtl');
  b.disabled = !S.allowed;
  b.classList.toggle('on', S.allowed && S.controlOn);
  b.textContent = !S.allowed ? '仅观看（对方未授权）' : (S.controlOn ? '控制：开' : '控制：关');
  $('view').classList.toggle('viewonly', !canControl());
}

function renderPeers() {
  $('btnPeers').textContent = `${S.peers.length} 人`;
  const menu = $('peersMenu');
  menu.textContent = '';
  for (const p of S.peers) {
    const row = document.createElement('div');
    row.className = 'peer';
    const name = document.createElement('span');
    const dot = document.createElement('i');
    dot.className = 'dot';
    dot.style.setProperty('--c', colorOf(p.n));
    name.append(dot, `#${p.n} ${p.name}${p.n === S.you ? '（你）' : ''}`);
    const st = document.createElement('span');
    st.className = 'muted';
    st.textContent = (p.control ? '可操作' : (p.allowed ? '只在看' : '未授权')) + (p.mic ? ' · 开麦' : '');
    row.append(name, st);
    menu.append(row);
  }
  if (S.hostMic) {
    const row = document.createElement('div');
    row.className = 'peer';
    const name = document.createElement('span');
    name.textContent = '被控端本人';
    const st = document.createElement('span');
    st.className = 'muted';
    st.textContent = '开麦';
    row.append(name, st);
    menu.append(row);
  }
}
// ---------- 多光标 ----------

// 和被控端 pointer.go 里的 cursorColors 保持一致（按编号轮流）。
const COLORS = ['#E5484D', '#3E63DD', '#30A46C', '#F76B15', '#8E4EC6', '#12A594'];
const colorOf = (n) => COLORS[(Math.max(1, n | 0) - 1) % COLORS.length];
const ARROW = 'M0 0V16.5L4.1 12.7L6.9 19L9.4 17.9L6.7 11.8H12Z';
const HOT_X = 4, HOT_Y = 3; // 箭头尖端在 32×32 图里的位置

// 发光的彩色箭头（自己的鼠标指针和别人的光标都用它）。color 只来自上面的固定色板。
function arrowSVG(color, id) {
  return `<svg xmlns="http://www.w3.org/2000/svg" width="32" height="32" viewBox="0 0 32 32">` +
    `<defs><filter id="${id}" x="-50%" y="-50%" width="200%" height="200%"><feGaussianBlur stdDeviation="1.5"/></filter></defs>` +
    `<g transform="translate(${HOT_X} ${HOT_Y}) scale(1.15)">` +
    `<path d="${ARROW}" fill="${color}" stroke="${color}" stroke-width="2.6" stroke-linejoin="round" filter="url(#${id})" opacity=".9"/>` +
    `<path d="${ARROW}" fill="${color}" stroke="#fff" stroke-width="1.3" stroke-linejoin="round"/></g></svg>`;
}

// 自己在画面上的鼠标指针换成自己颜色的箭头，和别人看到的一致。
function updateMyCursor() {
  if (!S.you) return;
  const color = colorOf(S.you);
  if (color === S.myColor) return;
  S.myColor = color;
  const url = 'data:image/svg+xml,' + encodeURIComponent(arrowSVG(color, 'me'));
  $('video').style.cursor = `url("${url}") ${HOT_X} ${HOT_Y}, default`;
}

function peerName(n) {
  const p = S.peers.find((x) => x.n === n);
  return p && p.name ? p.name : `#${n}`;
}

function cursorOf(n) {
  let c = S.cursors.get(n);
  if (c) return c;
  const el = document.createElement('div');
  el.className = 'rc';
  el.hidden = true;
  const color = colorOf(n);
  el.style.setProperty('--c', color);
  el.innerHTML = arrowSVG(color, 'g' + n);
  const tag = document.createElement('span');
  tag.className = 'rc-name';
  tag.textContent = peerName(n);
  el.append(tag);
  $('cursors').append(el);
  c = { el, tag, x: 0, y: 0, visible: false };
  S.cursors.set(n, c);
  return c;
}

function onMouseMsg(data) {
  let m;
  try { m = JSON.parse(data); } catch (e) { return; }
  if (m.t !== 'cur' || !Array.isArray(m.list)) return;
  // 这个通道不保证顺序：丢掉比已显示的更旧的包
  if (typeof m.s === 'number') {
    if (m.s <= S.curSeq) return;
    S.curSeq = m.s;
  }
  const seen = new Set();
  for (const e of m.list) {
    if (typeof e.n !== 'number' || e.n === S.you) continue;
    const c = cursorOf(e.n);
    c.x = Math.min(Math.max(+e.x || 0, 0), 1);
    c.y = Math.min(Math.max(+e.y || 0, 0), 1);
    c.visible = true;
    seen.add(e.n);
  }
  for (const [n, c] of S.cursors) if (!seen.has(n)) c.visible = false;
  placeCursors();
}

function placeCursors() {
  const v = $('video');
  const vw = v.videoWidth, vh = v.videoHeight;
  const r = v.getBoundingClientRect();
  const scale = vw && vh ? Math.min(r.width / vw, r.height / vh) : 0;
  const w = vw * scale, h = vh * scale, ox = (r.width - w) / 2, oy = (r.height - h) / 2;
  for (const [n, c] of S.cursors) {
    const show = scale > 0 && c.visible && n !== S.you;
    c.el.hidden = !show;
    if (show) c.el.style.transform = `translate(${(ox + c.x * w - HOT_X).toFixed(1)}px, ${(oy + c.y * h - HOT_Y).toFixed(1)}px)`;
  }
}

// 在线名单变了：更新名字，去掉已经离开的人的光标
function syncCursorNames() {
  const here = new Set(S.peers.map((p) => p.n));
  for (const [n, c] of S.cursors) {
    if (!here.has(n)) { c.el.remove(); S.cursors.delete(n); continue; }
    c.tag.textContent = peerName(n);
  }
  placeCursors();
}

function clearCursors() {
  for (const c of S.cursors.values()) c.el.remove();
  S.cursors.clear();
  S.curSeq = -1;
  S.myColor = '';
  $('video').style.cursor = '';
}

const r4 = (v) => Math.round(v * 10000) / 10000;

// object-fit: contain 会留黑边，坐标要换算到实际画面区域。
function toRemote(e) {
  const v = $('video');
  const vw = v.videoWidth, vh = v.videoHeight;
  if (!vw || !vh) return null;
  const r = v.getBoundingClientRect();
  const scale = Math.min(r.width / vw, r.height / vh);
  const w = vw * scale, h = vh * scale;
  const x = (e.clientX - (r.left + (r.width - w) / 2)) / w;
  const y = (e.clientY - (r.top + (r.height - h) / 2)) / h;
  return { x: r4(Math.min(Math.max(x, 0), 1)), y: r4(Math.min(Math.max(y, 0), 1)) };
}

function bindInput() {
  const v = $('video');
  let last = '';
  v.addEventListener('pointermove', (e) => {
    if (!S.connected) return;
    const p = toRemote(e);
    if (!p) return;
    const k = p.x + ',' + p.y;
    if (k === last) return;
    last = k;
    send(S.mouse, { t: 'm', x: p.x, y: p.y });
  });
  const hidePointer = () => { if (S.connected && last) { last = ''; send(S.mouse, { t: 'hide' }); } };
  v.addEventListener('pointerleave', hidePointer);
  window.addEventListener('blur', hidePointer);
  document.addEventListener('visibilitychange', () => { if (document.hidden) hidePointer(); });
  window.addEventListener('resize', placeCursors);
  v.addEventListener('resize', placeCursors);
  v.addEventListener('pointerdown', (e) => {
    if (!canControl()) return;
    e.preventDefault();
    v.focus();
    closeMenus();
    try { v.setPointerCapture(e.pointerId); } catch (err) { /* ignore */ }
    const p = toRemote(e);
    if (!p) return;
    S.buttons.add(e.button);
    send(S.ctl, { t: 'b', b: e.button, d: 1, x: p.x, y: p.y });
  });
  v.addEventListener('pointerup', (e) => {
    if (!canControl() || !S.buttons.has(e.button)) return;
    e.preventDefault();
    const p = toRemote(e) || { x: -1, y: -1 };
    S.buttons.delete(e.button);
    send(S.ctl, { t: 'b', b: e.button, d: 0, x: p.x, y: p.y });
  });
  v.addEventListener('contextmenu', (e) => e.preventDefault());
  v.addEventListener('auxclick', (e) => e.preventDefault());
  v.addEventListener('wheel', (e) => {
    if (!canControl()) return;
    e.preventDefault();
    // Windows 一格滚轮 = 120；Chrome 一格约 100 像素。
    const unit = e.deltaMode === 1 ? 40 : e.deltaMode === 2 ? 800 : 1.2;
    const dy = Math.round(-e.deltaY * unit), dx = Math.round(e.deltaX * unit);
    if (dx || dy) send(S.ctl, { t: 'w', dx, dy });
  }, { passive: false });

  window.addEventListener('keydown', onKey, true);
  window.addEventListener('keyup', onKey, true);
  document.addEventListener('paste', onPaste, true);
  window.addEventListener('blur', releaseAll);
  document.addEventListener('visibilitychange', () => { if (document.hidden) releaseAll(); });
}

function mapCode(code) {
  // Mac 上习惯用 Command，远端是 Windows，映射成 Ctrl。
  if (isMac && code === 'MetaLeft') return 'ControlLeft';
  if (isMac && code === 'MetaRight') return 'ControlRight';
  return code;
}

const isPasteCombo = (e) => (e.code === 'KeyV' && (e.ctrlKey || e.metaKey) && !e.altKey) || (e.code === 'Insert' && e.shiftKey);

function onKey(e) {
  if (!S.connected || $('view').hidden) return;
  if (!canControl()) return;
  const down = e.type === 'keydown';
  const code = mapCode(e.code);
  if (!code) return;
  // Ctrl+V：先让浏览器触发 paste 事件，把本机剪贴板同步过去，再把 V 发给远端。
  if (down && !e.repeat && isPasteCombo(e)) {
    S.pendingPaste = code;
    clearTimeout(S.pasteTimer);
    S.pasteTimer = setTimeout(flushPasteKey, 150);
    return;
  }
  e.preventDefault();
  e.stopPropagation();
  if (down) S.pressed.add(code);
  else if (!S.pressed.has(code)) return;
  else S.pressed.delete(code);
  send(S.ctl, { t: 'k', c: code, d: down ? 1 : 0 });
}

function flushPasteKey() {
  if (!S.pendingPaste) return;
  const code = S.pendingPaste;
  S.pendingPaste = null;
  S.pressed.add(code);
  send(S.ctl, { t: 'k', c: code, d: 1 });
}

function onPaste(e) {
  if (!S.connected || !canControl()) return;
  e.preventDefault();
  const text = e.clipboardData ? e.clipboardData.getData('text/plain') : '';
  if (text && (!S.info || S.info.clipboard !== false) && new Blob([text]).size <= 60000) send(S.ctl, { t: 'clip', text });
  clearTimeout(S.pasteTimer);
  flushPasteKey();
}

function releaseAll() {
  for (const c of S.pressed) send(S.ctl, { t: 'k', c, d: 0 });
  S.pressed.clear();
  for (const b of S.buttons) send(S.ctl, { t: 'b', b, d: 0, x: -1, y: -1 });
  S.buttons.clear();
}

function sendCombo(combo) {
  if (!canControl()) return;
  const keys = combo.split('+');
  for (const k of keys) send(S.ctl, { t: 'k', c: k, d: 1 });
  for (const k of keys.reverse()) send(S.ctl, { t: 'k', c: k, d: 0 });
  $('video').focus();
}

// ---------- 工具栏 ----------

function showBar() {
  $('bar').classList.add('show');
  clearTimeout(S.barTimer);
  S.barTimer = setTimeout(() => {
    if (!$('keysMenu').hidden || !$('peersMenu').hidden || document.activeElement === $('selQ')) return;
    $('bar').classList.remove('show');
  }, 2500);
}

function closeMenus() { $('keysMenu').hidden = true; $('peersMenu').hidden = true; }

function bindToolbar() {
  $('view').addEventListener('pointermove', (e) => { if (e.clientY < 56) showBar(); });
  $('bar').addEventListener('pointerenter', () => { clearTimeout(S.barTimer); $('bar').classList.add('show'); });
  $('bar').addEventListener('pointerleave', showBar);
  $('btnFs').onclick = toggleFullscreen;
  $('btnStats').onclick = () => { $('stats').hidden = !$('stats').hidden; $('video').focus(); };
  $('btnKeys').onclick = () => { $('peersMenu').hidden = true; $('keysMenu').hidden = !$('keysMenu').hidden; };
  $('btnPeers').onclick = () => { $('keysMenu').hidden = true; $('peersMenu').hidden = !$('peersMenu').hidden; };
  $('btnCtl').onclick = () => {
    if (!S.allowed) return;
    if (S.controlOn) releaseAll();
    S.controlOn = !S.controlOn;
    send(S.ctl, { t: 'ctl', on: S.controlOn });
    updateControlUI();
    $('video').focus();
  };
  $('btnMic').onclick = toggleMic;
  $('btnSpk').onclick = toggleSpeaker;
  updateAudioUI();
  $('selQ').onchange = () => { send(S.ctl, { t: 'q', v: $('selQ').value }); $('video').focus(); };
  $('btnBye').onclick = () => { releaseAll(); S.rejoin = ''; fail('已断开。', false); setStatus('已断开。'); };
  $('keysMenu').addEventListener('click', (e) => {
    const b = e.target.closest('button[data-combo]');
    if (!b) return;
    sendCombo(b.dataset.combo);
    closeMenus();
  });
  document.addEventListener('fullscreenchange', () => {
    $('btnFs').textContent = document.fullscreenElement ? '退出全屏' : '全屏';
    if (!document.fullscreenElement && navigator.keyboard && navigator.keyboard.unlock) navigator.keyboard.unlock();
  });
}

async function toggleFullscreen() {
  if (document.fullscreenElement) { await document.exitFullscreen().catch(() => {}); return; }
  try {
    await $('view').requestFullscreen({ navigationUI: 'hide' });
    // 全屏后锁定键盘：Win、Alt+Tab、Esc 等也能发给远端（仅 Chrome/Edge 且 https 页面）。
    if (navigator.keyboard && navigator.keyboard.lock) await navigator.keyboard.lock().catch(() => {});
  } catch (e) { /* ignore */ }
  $('video').focus();
}

function toast(text, ms, btnText, onBtn) {
  $('toastText').textContent = text;
  const btn = $('toastBtn');
  btn.hidden = !btnText;
  btn.textContent = btnText || '';
  btn.onclick = onBtn ? () => { $('toast').hidden = true; onBtn(); } : null;
  $('toast').hidden = false;
  clearTimeout(S.toastTimer);
  S.toastTimer = setTimeout(() => { $('toast').hidden = true; }, ms || 2500);
}

// ---------- 统计 ----------

function startStats() {
  stopStats();
  S.prev = null;
  S.statsTimer = setInterval(updateStats, 1000);
}

function stopStats() { clearInterval(S.statsTimer); S.statsTimer = 0; }

async function updateStats() {
  if (!S.pc) return;
  const st = await S.pc.getStats();
  let inb = null, pair = null, transport = null;
  st.forEach((r) => {
    if (r.type === 'inbound-rtp' && r.kind === 'video') inb = r;
    if (r.type === 'transport') transport = r;
  });
  if (transport && transport.selectedCandidatePairId) pair = st.get(transport.selectedCandidatePairId);
  if (!pair) st.forEach((r) => { if (r.type === 'candidate-pair' && r.nominated && r.state === 'succeeded') pair = r; });
  if (!inb) return;
  const now = inb.timestamp, p = S.prev;
  const d = (k) => (p ? (inb[k] || 0) - (p[k] || 0) : 0);
  const dt = p ? (now - p.timestamp) / 1000 : 1;
  const kbps = p ? Math.round(d('bytesReceived') * 8 / dt / 1000) : 0;
  const frames = d('framesDecoded');
  const decodeMs = frames > 0 ? (d('totalDecodeTime') / frames) * 1000 : 0;
  const emitted = d('jitterBufferEmittedCount');
  const jbMs = emitted > 0 ? (d('jitterBufferDelay') / emitted) * 1000 : 0;
  const procMs = frames > 0 && inb.totalProcessingDelay !== undefined ? (d('totalProcessingDelay') / frames) * 1000 : 0;
  const rtt = pair && pair.currentRoundTripTime !== undefined ? pair.currentRoundTripTime * 1000 : NaN;
  const fps = inb.framesPerSecond || 0;
  S.prev = inb;

  let route = '';
  if (pair) {
    const lc = st.get(pair.localCandidateId), rc = st.get(pair.remoteCandidateId);
    const relay = (lc && lc.candidateType === 'relay') || (rc && rc.candidateType === 'relay');
    route = relay ? 'TURN 中继' : '点对点直连';
  }
  const codec = inb.codecId ? st.get(inb.codecId) : null;
  const badge = $('badge');
  badge.textContent = `${isNaN(rtt) ? '—' : rtt.toFixed(0) + 'ms'} · ${fps.toFixed(0)}fps`;
  badge.classList.toggle('good', rtt < 60);
  badge.classList.toggle('warn', rtt >= 60);

  if ($('stats').hidden) return;
  const lines = [
    `路径     ${route}`,
    `往返延迟 ${isNaN(rtt) ? '—' : rtt.toFixed(1) + ' ms'}`,
    `分辨率   ${inb.frameWidth || 0}×${inb.frameHeight || 0}  ${fps.toFixed(0)} fps`,
    `码率     ${(kbps / 1000).toFixed(2)} Mbps`,
    `抖动缓冲 ${jbMs.toFixed(1)} ms`,
    `解码     ${decodeMs.toFixed(1)} ms/帧`,
    procMs ? `接收→解码 ${procMs.toFixed(1)} ms` : null,
    `丢包     ${inb.packetsLost || 0}  NACK ${inb.nackCount || 0}  PLI ${inb.pliCount || 0}`,
    codec ? `编码     ${codec.mimeType.split('/')[1]} ${(/profile-level-id=(\w+)/.exec(codec.sdpFmtpLine || '') || [])[1] || ''}` : null,
    S.info ? `对端     ${S.info.encoder}，${S.info.w}×${S.info.h}` : null,
    S.info && S.info.kbps ? `码率上限 ${(S.info.kbps / 1000).toFixed(1)} Mbps · ${S.info.fps} fps${S.info.auto ? '（自动适应中）' : ''}` : null,
    `在线     ${S.peers.length} 人`,
    audioLine(st),
    inb.decoderImplementation ? `解码器   ${inb.decoderImplementation}` : null,
  ];
  $('stats').textContent = lines.filter(Boolean).join('\n');
}

function audioLine(st) {
  let n = 0, kb = 0;
  st.forEach((r) => { if (r.type === 'inbound-rtp' && r.kind === 'audio' && r.bytesReceived > 0) { n++; kb += r.bytesReceived; } });
  return `声音     ${n} 路有数据${S.micOn ? '，你在开麦' : ''}`;
}

// ---------- 延迟探针 ----------

function startProbe() {
  const el = $('probe');
  el.hidden = false;
  const tick = () => { el.textContent = String(Date.now() % 1000000).padStart(6, '0'); requestAnimationFrame(tick); };
  tick();
}

bindInput();
bindToolbar();
init();
