import { BridgeError, HOST_NAME, type HostEvent } from './types';

function disconnectMessage(reason: string | undefined): string {
  // Browser diagnostics can contain paths or other local data. Only classify
  // known messages; never expose the raw diagnostic to extension pages.
  switch (reason?.trim()) {
    case 'Specified native messaging host not found.':
      return '浏览器找不到本地桥接。请重新运行安装程序，并勾选当前浏览器。';
    case 'Access to the specified native messaging host is forbidden.':
      return '浏览器拒绝了本地桥接访问。请检查扩展 ID 是否在 Host 允许列表中，以及浏览器策略。';
    case 'Failed to start native messaging host.':
      return '浏览器无法启动本地桥接。请检查 Host 文件是否存在或被安全软件拦截。';
    case 'Native host has exited.':
      return '本地桥接启动后退出。请检查配置文件和临时目录权限。';
    case 'Invalid message received from native host.':
      return '本地桥接通信格式无效。请重新安装匹配版本的扩展和 Host。';
    case 'Error when communicating with the native messaging host.':
      return '本地桥接通信中断。请检查 Host 是否意外退出。';
  }
  if (reason && /^Native Messaging host tried sending a message that is \d{1,10} bytes long\.$/.test(reason)) {
    return '本地桥接通信格式无效。请重新安装匹配版本的扩展和 Host。';
  }
  return '本地桥接未连接。请检查 Native Host 安装、扩展 ID 和配置文件。';
}

export class NativeClient {
  private port?: chrome.runtime.Port;
  private pending = new Map<string, { resolve: (e: HostEvent) => void; reject: (e: Error) => void; timer: ReturnType<typeof setTimeout> }>();
  constructor(private onEvent: (e: HostEvent) => void, private onDisconnect: () => void) {}
  get connected() { return !!this.port; }

  request(type: string, payload: unknown = {}, timeoutMs = 20_000): Promise<HostEvent> {
    if (!this.port) {
      this.port = chrome.runtime.connectNative(HOST_NAME);
      this.port.onMessage.addListener((e: HostEvent) => {
        if (!e || e.version !== 1 || typeof e.id !== 'string' || typeof e.type !== 'string' || !e.payload) return;
        const pending = this.pending.get(e.id);
        if (pending && e.type !== 'tools.progress') {
          clearTimeout(pending.timer);
          this.pending.delete(e.id);
          if (e.type === 'error') pending.reject(new BridgeError(String(e.payload.code), String(e.payload.message)));
          else pending.resolve(e);
        }
        this.onEvent(e);
      });
      this.port.onDisconnect.addListener(() => {
        const message = disconnectMessage(chrome.runtime.lastError?.message);
        this.port = undefined;
        for (const p of this.pending.values()) {
          clearTimeout(p.timer);
          p.reject(new BridgeError('HOST_DISCONNECTED', message));
        }
        this.pending.clear();
        this.onDisconnect();
      });
    }
    const id = crypto.randomUUID();
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        this.pending.delete(id);
        reject(new BridgeError('HOST_TIMEOUT', '本地桥接响应超时，请检查本地程序。'));
      }, timeoutMs);
      this.pending.set(id, { resolve, reject, timer });
      try { this.port!.postMessage({ version: 1, id, type, payload }); }
      catch { clearTimeout(timer); this.pending.delete(id); reject(new BridgeError('HOST_DISCONNECTED', '本地桥接连接失败。')); }
    });
  }
}
