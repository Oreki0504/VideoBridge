import { afterEach, expect, it, vi } from 'vitest';
import { NativeClient } from './native-client';
import { translateDynamicText } from './i18n';
afterEach(() => { vi.unstubAllGlobals(); vi.useRealTimers(); });

function nativeHarness() {
  type Request = { id: string; type: string };
  const connections: Array<{ receive: (e: unknown) => void; disconnect: () => void; requests: Request[] }> = [];
  const runtime: { lastError?: { message: string }; connectNative: ReturnType<typeof vi.fn> } = {
    connectNative: vi.fn(() => {
      const connection = { receive: (_: unknown) => {}, disconnect: () => {}, requests: [] as Request[] };
      connections.push(connection);
      return {
        onMessage: { addListener: (cb: typeof connection.receive) => { connection.receive = cb; } },
        onDisconnect: { addListener: (cb: typeof connection.disconnect) => { connection.disconnect = cb; } },
        postMessage: (request: Request) => { connection.requests.push(request); },
      };
    }),
  };
  vi.stubGlobal('chrome', { runtime });
  return { connections, runtime };
}

it.each([
  ['Specified native messaging host not found.', '浏览器找不到本地桥接'],
  ['Access to the specified native messaging host is forbidden.', '浏览器拒绝了本地桥接访问'],
  ['Failed to start native messaging host.', '浏览器无法启动本地桥接'],
  ['Native host has exited.', '本地桥接启动后退出'],
  ['Invalid message received from native host.', '本地桥接通信格式无效'],
  ['Native Messaging host tried sending a message that is 1234567890 bytes long.', '本地桥接通信格式无效'],
  ['Error when communicating with the native messaging host.', '本地桥接通信中断'],
])('classifies the known browser disconnect reason %s', async (reason, expected) => {
  const h = nativeHarness();
  const disconnected = vi.fn();
  const client = new NativeClient(vi.fn(), disconnected);
  const pending = client.request('host.status').catch(error => error);
  h.runtime.lastError = { message: reason };
  h.connections[0]!.disconnect();
  const error = await pending;
  expect(error.code).toBe('HOST_DISCONNECTED');
  expect(error.message).toContain(expected);
  expect(error.message).not.toContain(reason);
  expect(translateDynamicText(error.message, 'en')).not.toBe(error.message);
  expect(client.connected).toBe(false);
  expect(disconnected).toHaveBeenCalledOnce();
});

it.each([
  undefined,
  'Unknown failure at C:\\private\\sensitive.txt with token=secret',
  'Native host has exited. C:\\private\\sensitive.txt',
])('falls back without disclosing unknown browser diagnostics (%s)', async reason => {
  const h = nativeHarness();
  const client = new NativeClient(vi.fn(), vi.fn());
  const pending = client.request('host.status').catch(error => error);
  h.runtime.lastError = reason === undefined ? undefined : { message: reason };
  h.connections[0]!.disconnect();
  const error = await pending;
  expect(error.code).toBe('HOST_DISCONNECTED');
  expect(error.message).toBe('本地桥接未连接。请检查 Native Host 安装、扩展 ID 和配置文件。');
});

it('rejects all pending requests, clears their timers, and reconnects on retry', async () => {
  vi.useFakeTimers();
  const h = nativeHarness();
  const client = new NativeClient(vi.fn(), vi.fn());
  const first = client.request('host.status').catch(error => error);
  const second = client.request('download.cancel', { jobId: 'job' }).catch(error => error);
  h.runtime.lastError = { message: 'Native host has exited.' };
  h.connections[0]!.disconnect();
  for (const error of await Promise.all([first, second])) expect(error.code).toBe('HOST_DISCONNECTED');
  expect(vi.getTimerCount()).toBe(0);
  h.runtime.lastError = undefined;
  const retry = client.request('host.status');
  expect(h.runtime.connectNative).toHaveBeenCalledTimes(2);
  const connection = h.connections[1]!;
  connection.receive({ version: 1, id: connection.requests[0]!.id, type: 'host.status', payload: { version: '0.10.1' } });
  await expect(retry).resolves.toMatchObject({ type: 'host.status', payload: { version: '0.10.1' } });
  expect(client.connected).toBe(true);
  expect(vi.getTimerCount()).toBe(0);
});

it('keeps installation pending through progress and resolves on final status', async () => {
  vi.useFakeTimers();
  let receive: (e: unknown) => void = () => {};
  let request: {id: string};
  vi.stubGlobal('chrome', {runtime: {connectNative: () => ({
    onMessage: {addListener: (cb: typeof receive) => {receive = cb;}},
    onDisconnect: {addListener: () => {}},
    postMessage: (e: typeof request) => {request=e;},
  })}});
  const client = new NativeClient(vi.fn(), vi.fn());
  let completed=false;
  const pending=client.request('host.tools.ensure',{},16*60_000).then(() => {completed=true;});
  receive({version:1,id:request!.id,type:'tools.progress',payload:{message:'downloading'}});
  await vi.advanceTimersByTimeAsync(30_000);
  expect(completed).toBe(false);
  receive({version:1,id:request!.id,type:'host.status',payload:{tools:[]}});
  await pending;
  expect(completed).toBe(true);
});
