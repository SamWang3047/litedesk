// LiteDesk 信令服务（Cloudflare Workers + Durable Objects）。
//
// 和 Go 版 `litedesk server` 说同一套协议：每个设备 ID 对应一个 Durable Object（一个“房间”），
// 被控端和控制端的 WebSocket 都连进这个房间，房间只负责互相转发握手消息。
// 握手内容由两端用密码签名，这里看不到密码、也改不了内容；视频和键鼠走点对点加密通道，不经过这里。
//
// 用 WebSocket Hibernation API：被控端长期挂着等连接时，房间可以休眠，不占计算时长。
// 被控端每 20 秒发文本 "ping"，由运行时自动回 "pong"，不会唤醒房间。

import { DurableObject } from "cloudflare:workers";

interface RateLimit {
  limit(opts: { key: string }): Promise<{ success: boolean }>;
}

export interface Env {
  ROOMS: DurableObjectNamespace<Room>;
  ASSETS: Fetcher;
  VIEWER_LIMIT?: RateLimit;
  TURN_LIMIT?: RateLimit;
  TURN_KEY_ID?: string;
  TURN_KEY_API_TOKEN?: string;
}

const VERSION = "0.3.0";
const MAX_MSG = 64 * 1024;
const MAX_VIEWERS = 8;
const HOST_STALE_MS = 75_000; // 被控端每 20 秒 ping 一次，75 秒没动静视为已掉线
const TURN_TTL_S = 8 * 3600;

const SECURITY_HEADERS: Record<string, string> = {
  "Content-Security-Policy":
    "default-src 'self'; connect-src 'self' ws: wss:; media-src 'self' blob:; img-src 'self' data:; style-src 'self'; script-src 'self'; frame-ancestors 'none'",
  "X-Frame-Options": "DENY",
  "X-Content-Type-Options": "nosniff",
  "Referrer-Policy": "no-referrer",
};

function clientIP(req: Request): string {
  return req.headers.get("CF-Connecting-IP") || "unknown";
}

export default {
  async fetch(req: Request, env: Env): Promise<Response> {
    const url = new URL(req.url);

    if (url.pathname === "/ws") {
      if ((req.headers.get("Upgrade") || "").toLowerCase() !== "websocket") {
        return new Response("expected websocket", { status: 426 });
      }
      const id = (url.searchParams.get("id") || "").replace(/\D/g, "");
      const role = url.searchParams.get("role");
      if (id.length < 6 || id.length > 12 || (role !== "host" && role !== "viewer")) {
        return new Response("bad request", { status: 400 });
      }
      // 挡住对设备 ID 的批量扫描（密码另有被控端的错误锁定保护）。
      if (role === "viewer" && env.VIEWER_LIMIT) {
        const { success } = await env.VIEWER_LIMIT.limit({ key: clientIP(req) });
        if (!success) return new Response("too many requests", { status: 429 });
      }
      return env.ROOMS.getByName(id).fetch(req);
    }

    if (url.pathname === "/api/info") {
      return Response.json({ version: VERSION, lanHostId: "" }, { headers: { "Cache-Control": "no-store" } });
    }

    const res = await env.ASSETS.fetch(req);
    const out = new Response(res.body, res);
    for (const [k, v] of Object.entries(SECURITY_HEADERS)) out.headers.set(k, v);
    return out;
  },
} satisfies ExportedHandler<Env>;

type HostAtt = { role: "host"; key: string; ip: string; since: number; replaced?: boolean };
type ViewerAtt = { role: "viewer"; cid: string; ip: string };
type Att = HostAtt | ViewerAtt;

export class Room extends DurableObject<Env> {
  constructor(ctx: DurableObjectState, env: Env) {
    super(ctx, env);
    ctx.setWebSocketAutoResponse(new WebSocketRequestResponsePair("ping", "pong"));
  }

  private att(ws: WebSocket): Att | null {
    return ws.deserializeAttachment() as Att | null;
  }

  private host(): WebSocket | undefined {
    return this.ctx.getWebSockets("host").find((ws) => {
      const a = this.att(ws);
      return ws.readyState === WebSocket.OPEN && a?.role === "host" && !a.replaced;
    });
  }

  private viewer(cid: unknown): WebSocket | undefined {
    if (typeof cid !== "string" || !/^c[0-9a-f]{12}$/.test(cid)) return undefined;
    return this.ctx.getWebSockets(cid)[0];
  }

  // 被控端是否还活着：看自动回复 pong 的时间戳。
  private hostAlive(ws: WebSocket): boolean {
    const a = this.att(ws) as HostAtt;
    const last = this.ctx.getWebSocketAutoResponseTimestamp(ws)?.getTime() ?? a.since;
    return Date.now() - Math.max(last, a.since) < HOST_STALE_MS;
  }

  private reject(code: string): Response {
    const [client, server] = Object.values(new WebSocketPair());
    server.accept();
    server.send(JSON.stringify({ type: "error", code }));
    server.close(1000, code);
    return new Response(null, { status: 101, webSocket: client });
  }

  async fetch(req: Request): Promise<Response> {
    const url = new URL(req.url);
    const role = url.searchParams.get("role");
    const ip = clientIP(req);

    if (role === "host") {
      const key = url.searchParams.get("key") || "";
      const existing = this.host();
      if (existing) {
        const a = this.att(existing) as HostAtt;
        // 同一个被控端进程重连（key 相同），或旧连接早已没有心跳：顶掉旧连接。其余情况视为 ID 被占用。
        if ((key.length >= 16 && a.key === key) || !this.hostAlive(existing)) {
          existing.serializeAttachment({ ...a, replaced: true });
          try { existing.close(4000, "replaced"); } catch { /* 已断开 */ }
        } else {
          return this.reject("id-in-use");
        }
      }
      const [client, server] = Object.values(new WebSocketPair());
      this.ctx.acceptWebSocket(server, ["host"]);
      server.serializeAttachment({ role: "host", key, ip, since: Date.now() } satisfies HostAtt);
      server.send(JSON.stringify({ type: "registered" }));
      return new Response(null, { status: 101, webSocket: client });
    }

    const host = this.host();
    if (!host) return this.reject("offline");
    if (this.ctx.getWebSockets("viewer").length >= MAX_VIEWERS) return this.reject("busy");
    const cid = "c" + crypto.randomUUID().replace(/-/g, "").slice(0, 12);
    const [client, server] = Object.values(new WebSocketPair());
    this.ctx.acceptWebSocket(server, ["viewer", cid]);
    server.serializeAttachment({ role: "viewer", cid, ip } satisfies ViewerAtt);
    host.send(JSON.stringify({ type: "join", cid, ip }));
    return new Response(null, { status: 101, webSocket: client });
  }

  async webSocketMessage(ws: WebSocket, message: string | ArrayBuffer): Promise<void> {
    if (typeof message !== "string" || message.length > MAX_MSG) {
      ws.close(1009, "message too big");
      return;
    }
    const a = this.att(ws);
    if (!a) return;

    if (a.role === "viewer") {
      try { JSON.parse(message); } catch { ws.close(1003, "bad json"); return; }
      // message 已确认是合法 JSON，直接拼进信封，避免二次序列化。
      this.host()?.send(`{"type":"msg","cid":${JSON.stringify(a.cid)},"data":${message}}`);
      return;
    }

    if (a.replaced) return;
    let m: { type?: string; cid?: unknown; data?: unknown; ttl?: unknown };
    try { m = JSON.parse(message); } catch { return; }
    if (m.type === "msg" && m.data !== undefined) {
      this.viewer(m.cid)?.send(JSON.stringify(m.data));
    } else if (m.type === "close") {
      const v = this.viewer(m.cid);
      if (v) try { v.close(1000, "closed"); } catch { /* ignore */ }
    } else if (m.type === "turn") {
      // ttl：被控端自己用 8 小时；给通过验证的控制端临时用 15 分钟。
      const ttl = typeof m.ttl === "number" ? Math.min(Math.max(Math.floor(m.ttl), 60), TURN_TTL_S) : TURN_TTL_S;
      ws.send(JSON.stringify({ type: "turn", iceServers: await this.issueTurn(a.ip, ttl) }));
    }
  }

  async webSocketClose(ws: WebSocket, code: number, reason: string): Promise<void> {
    try {
      if (code >= 1000 && code < 5000 && ![1004, 1005, 1006, 1015].includes(code)) ws.close(code, reason);
      else ws.close();
    } catch { /* 已关闭 */ }
    this.cleanup(ws);
  }

  async webSocketError(ws: WebSocket): Promise<void> {
    this.cleanup(ws);
  }

  private cleanup(ws: WebSocket): void {
    const a = this.att(ws);
    if (!a) return;
    if (a.role === "viewer") {
      this.host()?.send(JSON.stringify({ type: "leave", cid: a.cid }));
    } else if (!a.replaced) {
      for (const v of this.ctx.getWebSockets("viewer")) {
        try {
          v.send(JSON.stringify({ type: "error", code: "host-left" }));
          v.close(1000, "host-left");
        } catch { /* ignore */ }
      }
    }
  }

  // 签发短期 TURN 凭据。只有被控端能要；控制端的那份由被控端在验证过密钥之后转交。
  private async issueTurn(ip: string, ttl: number): Promise<unknown[]> {
    const { TURN_KEY_ID, TURN_KEY_API_TOKEN } = this.env;
    if (!TURN_KEY_ID || !TURN_KEY_API_TOKEN) return [];
    if (this.env.TURN_LIMIT) {
      const { success } = await this.env.TURN_LIMIT.limit({ key: ip });
      if (!success) return [];
    }
    const r = await fetch(`https://rtc.live.cloudflare.com/v1/turn/keys/${TURN_KEY_ID}/credentials/generate-ice-servers`, {
      method: "POST",
      headers: { Authorization: `Bearer ${TURN_KEY_API_TOKEN}`, "Content-Type": "application/json" },
      body: JSON.stringify({ ttl }),
    });
    if (!r.ok) {
      console.log("turn credential request failed", r.status);
      return [];
    }
    const j = (await r.json()) as { iceServers?: { urls: string | string[]; username?: string; credential?: string }[] };
    return (j.iceServers || [])
      .filter((s) => s.username) // 只要 TURN；STUN 被控端自己有
      .map((s) => ({
        ...s,
        // 53 端口在很多网络里不通，非 trickle ICE 时会拖慢候选收集。
        urls: (Array.isArray(s.urls) ? s.urls : [s.urls]).filter((u) => !/:53(\?|$)/.test(u)),
      }))
      .filter((s) => s.urls.length > 0);
  }
}
