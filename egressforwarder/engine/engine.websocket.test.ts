/**
 * @fileoverview WebSocket upgrades inside a `tls: terminate` window. The
 * origin is a TLS server in this process that speaks just enough WebSocket:
 * it checks the handshake the way a real server does, answers 101 with the
 * computed Sec-WebSocket-Accept, and echoes each text frame back. The engine
 * and the box run in a child process, because the engine checks the origin's
 * certificate against the CAs it was started with (NODE_EXTRA_CA_CERTS), and
 * the origin's CA is made here.
 */

import {afterEach, expect, test} from 'bun:test';
import {existsSync, mkdtempSync, readFileSync, writeFileSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {createHash, randomBytes} from 'node:crypto';
import * as net from 'node:net';
import * as tls from 'node:tls';
import {ensureCA, leafFor} from './engine.ts';

const cleanups: Array<() => void> = [];
afterEach(() => {
  while (cleanups.length) {
    cleanups.pop()!();
  }
});

const WS_GUID = '258EAFA5-E914-47DA-95CA-C5AB0DC85B11';

/** Returns the Sec-WebSocket-Accept a server computes for key. */
function accept(key: string): string {
  return createHash('sha1').update(key + WS_GUID).digest('base64');
}

/**
 * Encodes one final text frame with a payload under 126 bytes. A box's frame
 * is masked, as a client's must be; an origin's is not.
 */
function frame(text: string, masked: boolean): Buffer {
  const payload = Buffer.from(text, 'latin1');
  if (payload.length >= 126) {
    throw new Error('test frames stay under 126 bytes');
  }
  if (!masked) {
    return Buffer.concat([Buffer.from([0x81, payload.length]), payload]);
  }
  const mask = randomBytes(4);
  const body = Buffer.from(payload.map((b, i) => b ^ mask[i % 4]));
  const start = Buffer.from([0x81, 0x80 | payload.length]);
  return Buffer.concat([start, mask, body]);
}

/** The frames unframe decoded, and the bytes after them. */
interface Unframed {
  texts: string[];
  rest: Buffer;
}

/**
 * Decodes the complete frames at the front of buf. It returns their texts and
 * the bytes left over.
 */
function unframe(buf: Buffer): Unframed {
  const texts: string[] = [];
  for (;;) {
    if (buf.length < 2) {
      break;
    }
    const masked = (buf[1] & 0x80) !== 0;
    const len = buf[1] & 0x7f;
    const need = 2 + (masked ? 4 : 0) + len;
    if (len >= 126 || buf.length < need) {
      break;
    }
    const mask = masked ? buf.subarray(2, 6) : null;
    const data = buf.subarray(masked ? 6 : 2, need);
    const plain = Buffer.from(data.map((b, i) => (mask ? b ^ mask[i % 4] : b)));
    texts.push(plain.toString('latin1'));
    buf = buf.subarray(need);
  }
  return {texts, rest: buf};
}

/** Listens on a free loopback port and returns it. */
function listen(server: net.Server): Promise<number> {
  return new Promise((resolve) => {
    server.listen(0, '127.0.0.1', () => {
      resolve((server.address() as net.AddressInfo).port);
    });
  });
}

/** What wsOrigin does after it switched protocols. */
type OriginMode = 'echo' | 'stall' | 'slow';

/** A running wsOrigin and what it has seen. */
interface WsOrigin {
  port: number;
  /** Each request head, without its final CRLF CRLF. */
  heads: string[];
  /** The text of each frame, in mode "echo". */
  frames: string[];
  /** The bytes read after a 101, in modes "stall" and "slow". */
  switchedBytes: {n: number};
  /** Resolves with the time a switched connection closed. */
  closed: Promise<number>;
  /** The path of the origin's CA certificate. */
  ca: string;
}

const REFUSAL = 'HTTP/1.1 400 Bad Request\r\ncontent-length: 18\r\n' +
    'connection: close\r\n\r\nnot an upgrade ask';

/** Returns the value of header name in a request head, or ''. */
function headerOf(head: string, name: string): string {
  const line = head.split('\r\n').find(
      (l) => l.toLowerCase().startsWith(name + ':'));
  return line?.slice(name.length + 1).trim() ?? '';
}

/**
 * Starts a TLS origin for host. It records each request head. A head that
 * asks to upgrade to websocket, with a key, gets 101; any other head gets
 * REFUSAL. After a 101, in mode "echo" it echoes each text frame as
 * "echo:<text>", and a frame "bye" makes it close the connection. In mode
 * "stall" it stops reading. In mode "slow" it reads one chunk every 2 ms and
 * counts the bytes.
 */
async function wsOrigin(
    work: string, host: string, mode: OriginMode = 'echo'): Promise<WsOrigin> {
  ensureCA(join(work, 'origin-ca'));
  const leaf = await leafFor(join(work, 'origin-ca'), host);
  const heads: string[] = [];
  const frames: string[] = [];
  const switchedBytes = {n: 0};
  let closedResolve: (at: number) => void = () => {};
  const closed = new Promise<number>((r) => {
    closedResolve = r;
  });
  const server = tls.createServer({cert: leaf.cert, key: leaf.key}, (s) => {
    s.on('error', () => {});
    let buf = Buffer.alloc(0);
    let switched = false;
    s.on('data', (d: Buffer) => {
      buf = Buffer.concat([buf, d]);
      if (!switched) {
        const end = buf.indexOf('\r\n\r\n');
        if (end < 0) {
          return;
        }
        const head = buf.subarray(0, end).toString('latin1');
        buf = buf.subarray(end + 4);
        heads.push(head);
        const tokens = headerOf(head, 'connection')
                           .toLowerCase()
                           .split(',')
                           .map((t) => t.trim());
        const asksUpgrade = tokens.includes('upgrade') &&
            headerOf(head, 'upgrade').toLowerCase() === 'websocket';
        const key = headerOf(head, 'sec-websocket-key');
        if (!asksUpgrade || !key) {
          s.end(REFUSAL);
          return;
        }
        switched = true;
        s.on('close', () => {
          closedResolve(Date.now());
        });
        s.write(
            'HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n' +
            'Connection: Upgrade\r\n' +
            `Sec-WebSocket-Accept: ${accept(key)}\r\n\r\n`);
        if (mode !== 'echo') {
          s.removeAllListeners('data');
          switchedBytes.n += buf.length;
          if (mode === 'stall') {
            s.pause();
            return;
          }
          s.on('data', (more: Buffer) => {
            switchedBytes.n += more.length;
            s.pause();
            setTimeout(() => {
              s.resume();
            }, 2);
          });
          return;
        }
      }
      const {texts, rest} = unframe(buf);
      buf = rest;
      for (const t of texts) {
        frames.push(t);
        if (t === 'bye') {
          s.end();
          return;
        }
        s.write(frame('echo:' + t, false));
      }
    });
  });
  server.on('tlsClientError', () => {});
  const port = await listen(server);
  cleanups.push(() => {
    server.close();
  });
  const ca = join(work, 'origin-ca', 'ca.crt');
  return {port, heads, frames, switchedBytes, closed, ca};
}

/**
 * The child: it starts the engine with the chain it is given, and with the
 * engine settings in job.engine, then plays the box. It sends CONNECT, makes
 * a TLS handshake trusting the engine's CA, sends the handshake, and runs the
 * steps: ["send", latin1], ["read", n] (wait for n more bytes after the
 * response head), ["end"] (the box closes), ["wait-close"] (wait for the
 * engine to close the stream), ["hold", ms], ["blast", n] (start sending n
 * zero bytes, as fast as they are taken) or ["pending"] (note how many of
 * those bytes have been taken so far) or ["blasted"] (wait until all of them
 * have been taken). Each wait gives up after 3 s. It prints the response
 * head, the bytes after it, how each wait ended, the notes, the most "close"
 * or "drain" listeners any one emitter in the process held, and the time it
 * is about to exit. Its exit closes every connection the engine holds, so a
 * test that something closed must see it close before exitingAt.
 */
const HARNESS = `
import * as net from 'node:net';
import * as tls from 'node:tls';
import {readFileSync} from 'node:fs';
import {EventEmitter} from 'node:events';
let maxListeners = 0;
for (const verb of ['on', 'once', 'addListener']) {
  const orig = EventEmitter.prototype[verb];
  EventEmitter.prototype[verb] = function(ev, fn) {
    const r = orig.call(this, ev, fn);
    if (ev === 'close' || ev === 'drain') {
      maxListeners = Math.max(maxListeners, this.listenerCount(ev));
    }
    return r;
  };
}
import {start} from ${JSON.stringify(join(import.meta.dir, 'engine.ts'))};
const job = JSON.parse(process.argv[2]);
await start({
  socket: job.work + '/e.sock',
  caDir: job.work + '/engine-ca',
  allow: ['*'],
  chain: job.chain,
  allowLocal: ['127.0.0.1'],
  resolve: async () => ['127.0.0.1'],
  ...(job.engine ?? {}),
});
const c = net.connect(job.work + '/e.sock', () => {
  c.write('CONNECT ' + job.host + ':' + job.port + ' HTTP/1.1\\r\\n' +
      'Host: ' + job.host + '\\r\\n\\r\\n');
});
await new Promise((r) => {
  c.once('data', r);
});
const t = tls.connect({
  socket: c,
  servername: job.host,
  ca: readFileSync(job.work + '/engine-ca/ca.crt'),
  ALPNProtocols: ['http/1.1'],
});
await new Promise((r) => {
  t.once('secureConnect', r);
});
let raw = Buffer.alloc(0);
let closed = false;
const wakers = [];
const wake = () => {
  while (wakers.length) {
    wakers.shift()();
  }
};
t.on('data', (d) => {
  raw = Buffer.concat([raw, d]);
  wake();
});
t.on('error', () => {});
t.on('close', () => {
  closed = true;
  wake();
});
const until = (ok) => new Promise((resolve) => {
  const timer = setTimeout(() => {
    resolve('timeout');
  }, 3000);
  const check = () => {
    if (ok()) {
      clearTimeout(timer);
      resolve('ok');
    } else if (closed) {
      clearTimeout(timer);
      resolve('closed');
    } else {
      wakers.push(check);
    }
  };
  check();
});
const headEnd = () => raw.indexOf('\\r\\n\\r\\n');
t.write(Buffer.from(job.handshake, 'latin1'));
const waits = [];
const notes = [];
// blast sends n zero bytes in 64 KiB writes, each after the last was taken,
// in the background, and counts what it has handed over.
let blastSent = 0;
const blast = async (n) => {
  const chunk = Buffer.alloc(65536);
  while (blastSent < n && !closed) {
    const ok = t.write(chunk);
    blastSent += chunk.length;
    if (!ok) {
      await new Promise((r) => {
        const done = () => {
          t.removeListener('drain', done);
          t.removeListener('close', done);
          r();
        };
        t.on('drain', done);
        t.on('close', done);
      });
    }
  }
};
let blasting = Promise.resolve();
waits.push(await until(() => headEnd() >= 0));
let want = 0;
const afterHead = () => raw.length - headEnd() - 4;
for (const step of job.steps) {
  if (step[0] === 'send') {
    t.write(Buffer.from(step[1], 'latin1'));
  }
  if (step[0] === 'read') {
    want += step[1];
    waits.push(await until(() => headEnd() >= 0 && afterHead() >= want));
  }
  if (step[0] === 'end') {
    t.end();
  }
  if (step[0] === 'wait-close') {
    const r = await until(() => closed);
    waits.push(r === 'ok' || r === 'closed' ? 'closed' : r);
  }
  if (step[0] === 'hold') {
    await new Promise((r) => {
      setTimeout(r, step[1]);
    });
  }
  if (step[0] === 'blast') {
    blasting = blast(step[1]);
  }
  if (step[0] === 'blasted') {
    const timeout = new Promise((r) => {
      setTimeout(() => {
        r('timeout');
      }, 3000);
    });
    waits.push(await Promise.race([blasting.then(() => 'ok'), timeout]));
  }
  if (step[0] === 'pending') {
    notes.push(blastSent);
  }
}
const end = headEnd();
const head = end >= 0 ? raw.subarray(0, end) : raw;
const after = end >= 0 ? raw.subarray(end + 4).toString('latin1') : '';
console.log(JSON.stringify({
  head: head.toString('latin1'),
  after,
  waits,
  notes,
  maxListeners,
  exitingAt: Date.now(),
}));
process.exit(0);
`;

/** One step of the child's script (see HARNESS). */
type Step = Array<string | number>;

/** What the child is asked to do. */
interface Job {
  host: string;
  port: number;
  chain: object[];
  handshake: string;
  steps: Step[];
  /** Engine settings that replace the child's defaults. */
  engine?: object;
}

/** What the child printed. */
interface BoxOutput {
  head: string;
  after: string;
  waits: string[];
  notes: number[];
  maxListeners: number;
  exitingAt: number;
}

/** One line of the connection ledger. */
type LedgerEntry = Record<string, unknown>;

/** What the child printed, and the ledger the engine wrote. */
interface BoxResult extends BoxOutput {
  ledger: LedgerEntry[];
}

/** Runs the child and returns what it printed, and the ledger. */
async function box(
    work: string, job: Job, originCA: string): Promise<BoxResult> {
  const harness = join(work, 'harness.ts');
  writeFileSync(harness, HARNESS);
  const log = join(work, 'connect.jsonl');
  const argv = [process.execPath, harness, JSON.stringify({work, ...job})];
  const child = Bun.spawn(argv, {
    env: {
      ...process.env,
      NODE_EXTRA_CA_CERTS: originCA,
      DABS_CONNECT_LOG: log,
      DABS_UPSTREAM_PROXY: '',
    },
    stdout: 'pipe',
    stderr: 'pipe',
  });
  const out = await new Response(child.stdout).text();
  const err = await new Response(child.stderr).text();
  await child.exited;
  const last = out.trim().split('\n').pop() ?? '';
  if (!last.startsWith('{')) {
    throw new Error(`harness printed no result; stderr: ${err}`);
  }
  const ledger: LedgerEntry[] = existsSync(log) ?
      readFileSync(log, 'utf8')
          .trim()
          .split('\n')
          .filter(Boolean)
          .map((l) => JSON.parse(l) as LedgerEntry) :
      [];
  return {...(JSON.parse(last) as BoxOutput), ledger};
}

/** Returns the ledger entries of kind t. */
function entries(ledger: LedgerEntry[], t: string): LedgerEntry[] {
  return ledger.filter((e) => e.t === t);
}

/** Returns the status line of a response head. */
function statusLine(head: string): string {
  return head.split('\r\n')[0];
}

/** Resolves with the time o's switched connection closed, or Infinity. */
function originClosed(o: WsOrigin): Promise<number> {
  return Promise.race([o.closed, Bun.sleep(3000).then(() => Infinity)]);
}

const KEY = 'dGhlIHNhbXBsZSBub25jZQ==';

/** Returns a WebSocket handshake for host, with extra header lines. */
function handshake(host: string, extra = ''): string {
  return `GET /chat HTTP/1.1\r\nHost: ${host}\r\nUpgrade: websocket\r\n` +
      `Connection: Upgrade\r\nSec-WebSocket-Key: ${KEY}\r\n` +
      `Sec-WebSocket-Version: 13\r\n${extra}\r\n`;
}

const WINDOW = [{tls: 'terminate'}, {tls: 'originate'}];

/** Returns a box frame as the latin1 text a "send" step carries. */
function boxFrame(text: string): string {
  return frame(text, true).toString('latin1');
}

/** Returns the length of an origin frame, for a "read" step. */
function originFrameLength(text: string): number {
  return frame(text, false).length;
}

/** Writes a hook module that returns `body` from its factory. */
function moduleFile(work: string, name: string, body: string): string {
  const p = join(work, name + '.ts');
  writeFileSync(p, `export default () => (${body});\n`);
  return p;
}

/** Makes a fresh work directory for one test. */
function workDir(): string {
  return mkdtempSync(join(tmpdir(), 'dabs-ws-'));
}

test(
    'a WebSocket handshake through a terminate window gets 101, and frames ' +
        'reach the origin and come back',
    async () => {
      const work = workDir();
      const host = 'ws-echo.test';
      const o = await wsOrigin(work, host);
      const r = await box(
          work, {
            host,
            port: o.port,
            chain: WINDOW,
            handshake: handshake(host),
            steps: [
              ['send', boxFrame('hello')],
              ['read', originFrameLength('echo:hello')],
            ],
          },
          o.ca);

      expect(statusLine(r.head)).toBe('HTTP/1.1 101 Switching Protocols');
      expect(r.head.toLowerCase())
          .toContain(`sec-websocket-accept: ${accept(KEY).toLowerCase()}`);
      expect(r.head.toLowerCase()).not.toContain('transfer-encoding');
      expect(r.waits).toEqual(['ok', 'ok']);
      // The origin saw the upgrade ask, not a request the engine closed.
      expect(o.heads).toHaveLength(1);
      expect(o.heads[0].toLowerCase()).toContain('\r\nconnection: upgrade');
      expect(o.heads[0].toLowerCase()).toContain('\r\nupgrade: websocket');
      expect(o.frames).toEqual(['hello']);
      expect(unframe(Buffer.from(r.after, 'latin1')).texts).toEqual([
        'echo:hello',
      ]);
      const upgrades = entries(r.ledger, 'upgrade')
                           .map((e) => [e.host, e.path, e.protocol]);
      expect(upgrades).toEqual([[host, '/chat', 'websocket']]);
      const connects =
          entries(r.ledger, 'connect').map((e) => [e.host, e.verdict]);
      expect(connects).toEqual([[host, 'inspect'], [host, 'originate']]);
    });

test(
    'a module\'s onRequest header reaches the origin\'s handshake, and its ' +
        'onResponse sees the 101',
    async () => {
      const work = workDir();
      const host = 'ws-cred.test';
      const o = await wsOrigin(work, host);
      const mod = moduleFile(work, 'cred', `{
    onRequest() {
      return {headers: {authorization: 'Bearer from-the-hook'}};
    },
    onResponse(head) {
      return {headers: {'x-seen-status': String(head.status)}};
    },
    onRequestChunk() {
      return 'CHANGED';
    },
    onResponseChunk() {
      return 'CHANGED';
    },
  }`);
      const chain =
          [{tls: 'terminate'}, {name: 'cred', module: mod}, {tls: 'originate'}];
      const r = await box(
          work, {
            host,
            port: o.port,
            chain,
            handshake: handshake(host),
            steps: [
              ['send', boxFrame('hi')],
              ['read', originFrameLength('echo:hi')],
            ],
          },
          o.ca);

      expect(statusLine(r.head)).toBe('HTTP/1.1 101 Switching Protocols');
      expect(o.heads[0].toLowerCase())
          .toContain('\r\nauthorization: bearer from-the-hook');
      expect(r.head.toLowerCase()).toContain('\r\nx-seen-status: 101');
      // The chunk hooks would replace every chunk; the frames pass untouched.
      expect(o.frames).toEqual(['hi']);
      expect(unframe(Buffer.from(r.after, 'latin1')).texts).toEqual([
        'echo:hi',
      ]);
    });

test(
    'a module that denies the handshake stops it before the origin',
    async () => {
      const work = workDir();
      const host = 'ws-deny.test';
      const o = await wsOrigin(work, host);
      const mod = moduleFile(work, 'deny', `{
    onRequest(head) {
      if (head.headers.upgrade) {
        return {action: 'deny', body: 'no sockets'};
      }
      return undefined;
    },
  }`);
      const chain =
          [{tls: 'terminate'}, {name: 'deny', module: mod}, {tls: 'originate'}];
      const r = await box(
          work, {
            host,
            port: o.port,
            chain,
            handshake: handshake(host),
            steps: [['wait-close']],
          },
          o.ca);

      expect(statusLine(r.head)).toBe('HTTP/1.1 403');
      expect(r.after).toContain('no sockets');
      expect(o.heads).toEqual([]);
      expect(entries(r.ledger, 'upgrade')).toEqual([]);
    });

test(
    'an origin that answers an upgrade with anything but 101 is relayed as a ' +
        'normal response',
    async () => {
      const work = workDir();
      const host = 'ws-refuse.test';
      const o = await wsOrigin(work, host);
      // No Sec-WebSocket-Key, so the origin answers 400 with a body.
      const ask = `GET /chat HTTP/1.1\r\nHost: ${host}\r\n` +
          'Upgrade: websocket\r\nConnection: Upgrade\r\n\r\n';
      const r = await box(
          work, {
            host,
            port: o.port,
            chain: WINDOW,
            handshake: ask,
            steps: [['wait-close']],
          },
          o.ca);

      expect(o.heads).toHaveLength(1);
      expect(o.heads[0].toLowerCase()).toContain('\r\nconnection: upgrade');
      expect(statusLine(r.head)).toBe('HTTP/1.1 400');
      expect(r.head.toLowerCase()).toContain('transfer-encoding: chunked');
      expect(r.after).toBe('12\r\nnot an upgrade ask\r\n0\r\n\r\n');
      expect(r.waits).toEqual(['ok', 'closed']);
      expect(entries(r.ledger, 'upgrade')).toEqual([]);
      const statuses = entries(r.ledger, 'upstream').map((e) => e.status);
      expect(statuses).toEqual([400]);
    });

test(
    'when the box closes a switched connection, the origin\'s side closes',
    async () => {
      const work = workDir();
      const host = 'ws-boxclose.test';
      const o = await wsOrigin(work, host);
      const r = await box(
          work, {
            host,
            port: o.port,
            chain: WINDOW,
            handshake: handshake(host),
            steps: [
              ['send', boxFrame('one')],
              ['read', originFrameLength('echo:one')],
              ['end'],
              ['hold', 1500],
            ],
          },
          o.ca);

      expect(r.waits).toEqual(['ok', 'ok']);
      // The anchor: the connection was switched and carried a frame.
      expect(o.frames).toEqual(['one']);
      // The child's exit would close the origin's side too, so it must have
      // closed while the child still ran.
      expect(await originClosed(o)).toBeLessThan(r.exitingAt);
      // A masked "one" is 9 bytes up; an unmasked "echo:one" is 10 bytes down.
      const closes = entries(r.ledger, 'upgrade-close').map((e) => {
        return [e.host, e.closedBy, e.bytesUp, e.bytesDown];
      });
      expect(closes).toEqual([[host, 'box', 9, 10]]);
    });

test(
    'when the origin closes a switched connection, the box\'s side closes',
    async () => {
      const work = workDir();
      const host = 'ws-originclose.test';
      const o = await wsOrigin(work, host);
      const r = await box(
          work, {
            host,
            port: o.port,
            chain: WINDOW,
            handshake: handshake(host),
            steps: [
              ['send', boxFrame('one')],
              ['read', originFrameLength('echo:one')],
              ['send', boxFrame('bye')],
              ['wait-close'],
            ],
          },
          o.ca);

      expect(statusLine(r.head)).toBe('HTTP/1.1 101 Switching Protocols');
      expect(o.frames).toEqual(['one', 'bye']);
      expect(r.waits).toEqual(['ok', 'ok', 'closed']);
      const closes =
          entries(r.ledger, 'upgrade-close').map((e) => [e.host, e.closedBy]);
      expect(closes).toEqual([[host, 'origin']]);
    });

test(
    'a module that changes the origin\'s 101 to another status ends the ' +
        'upgrade with that status',
    async () => {
      const work = workDir();
      const host = 'ws-veto.test';
      const o = await wsOrigin(work, host);
      const mod = moduleFile(work, 'veto', `{
    onResponse(head) {
      return head.status === 101 ? {status: 403} : undefined;
    },
  }`);
      const chain =
          [{tls: 'terminate'}, {name: 'veto', module: mod}, {tls: 'originate'}];
      const r = await box(
          work, {
            host,
            port: o.port,
            chain,
            handshake: handshake(host),
            steps: [['wait-close'], ['hold', 500]],
          },
          o.ca);

      // The anchor: the origin did switch.
      expect(o.heads).toHaveLength(1);
      expect(statusLine(r.head)).toBe('HTTP/1.1 403');
      expect(r.after).toBe('0\r\n\r\n');
      expect(r.waits).toEqual(['ok', 'closed']);
      expect(await originClosed(o)).toBeLessThan(r.exitingAt);
      expect(entries(r.ledger, 'upgrade')).toEqual([]);
    });

test(
    'a header with CRLF on the 101 is answered 502, so a hook cannot add a ' +
        'header',
    async () => {
      const work = workDir();
      const host = 'ws-crlf.test';
      const o = await wsOrigin(work, host);
      const mod = moduleFile(work, 'crlf', `{
    onResponse() {
      return {headers: {'x-note': 'a\\r\\nx-added: 1'}};
    },
  }`);
      const chain =
          [{tls: 'terminate'}, {name: 'crlf', module: mod}, {tls: 'originate'}];
      const r = await box(
          work, {
            host,
            port: o.port,
            chain,
            handshake: handshake(host),
            steps: [['wait-close']],
          },
          o.ca);

      expect(o.heads).toHaveLength(1);
      expect(r.head).toBe('HTTP/1.1 502 Bad Gateway');
      expect(entries(r.ledger, 'upgrade')).toEqual([]);
    });

test(
    'a header name with CRLF on the 101 is answered 502, so a hook cannot ' +
        'add a header',
    async () => {
      const work = workDir();
      const host = 'ws-crlf-name.test';
      const o = await wsOrigin(work, host);
      const mod = moduleFile(work, 'crlfname', `{
    onResponse() {
      return {headers: {'x-note: a\\r\\nx-added': '1'}};
    },
  }`);
      const chain = [
        {tls: 'terminate'},
        {name: 'crlfname', module: mod},
        {tls: 'originate'},
      ];
      const r = await box(
          work, {
            host,
            port: o.port,
            chain,
            handshake: handshake(host),
            steps: [['wait-close']],
          },
          o.ca);

      expect(o.heads).toHaveLength(1);
      expect(r.head).toBe('HTTP/1.1 502 Bad Gateway');
      expect(entries(r.ledger, 'upgrade')).toEqual([]);
    });

test(
    'a header name with CRLF on an answer that is not a 101 is answered 502',
    async () => {
      const work = workDir();
      const host = 'ws-crlf-name-403.test';
      const o = await wsOrigin(work, host);
      const mod = moduleFile(work, 'crlfname403', `{
    onResponse(head) {
      return head.status === 101 ?
          {status: 403, headers: {'x-note: a\\r\\nx-added': '1'}} :
          undefined;
    },
  }`);
      const chain = [
        {tls: 'terminate'},
        {name: 'crlfname403', module: mod},
        {tls: 'originate'},
      ];
      const r = await box(
          work, {
            host,
            port: o.port,
            chain,
            handshake: handshake(host),
            steps: [['wait-close']],
          },
          o.ca);

      expect(o.heads).toHaveLength(1);
      expect(r.head).toBe('HTTP/1.1 502 Bad Gateway');
      expect(entries(r.ledger, 'upgrade')).toEqual([]);
    });

test(
    'a header value with a character above 0xFF on the 101 is answered ' +
        '502, since latin1 would turn U+010D U+010A into CRLF',
    async () => {
      const work = workDir();
      const host = 'ws-wide.test';
      const o = await wsOrigin(work, host);
      const mod = moduleFile(work, 'wide', `{
    onResponse(head) {
      return {headers: {'x-note': 'a\\u010d\\u010ax-added: 1'}};
    },
  }`);
      const chain =
          [{tls: 'terminate'}, {name: 'wide', module: mod}, {tls: 'originate'}];
      const r = await box(
          work, {
            host,
            port: o.port,
            chain,
            handshake: handshake(host),
            steps: [['wait-close']],
          },
          o.ca);

      expect(o.heads).toHaveLength(1);
      expect(r.head).toBe('HTTP/1.1 502 Bad Gateway');
      expect(entries(r.ledger, 'upgrade')).toEqual([]);
    });

test(
    'a header value with a character above 0xFF on an answer that is not ' +
        'a 101 is answered 502',
    async () => {
      const work = workDir();
      const host = 'ws-wide-403.test';
      const o = await wsOrigin(work, host);
      const mod = moduleFile(work, 'wide403', `{
    onResponse(head) {
      return head.status === 101 ?
          {status: 403, headers: {'x-note': 'a\\u010d\\u010ax-added: 1'}} :
          undefined;
    },
  }`);
      const chain = [
        {tls: 'terminate'},
        {name: 'wide403', module: mod},
        {tls: 'originate'},
      ];
      const r = await box(
          work, {
            host,
            port: o.port,
            chain,
            handshake: handshake(host),
            steps: [['wait-close']],
          },
          o.ca);

      expect(o.heads).toHaveLength(1);
      expect(r.head).toBe('HTTP/1.1 502 Bad Gateway');
      expect(entries(r.ledger, 'upgrade')).toEqual([]);
    });

const MB = 1 << 20;

test(
    'a box that sends fast to an origin that stops reading is held back, not ' +
        'buffered in the engine',
    async () => {
      const work = workDir();
      const host = 'ws-stall.test';
      const o = await wsOrigin(work, host, 'stall');
      const r = await box(
          work, {
            host,
            port: o.port,
            chain: WINDOW,
            handshake: handshake(host),
            steps: [['blast', 64 * MB], ['hold', 1500], ['pending']],
          },
          o.ca);

      expect(statusLine(r.head)).toBe('HTTP/1.1 101 Switching Protocols');
      // What the engine took is what the box no longer holds. The engine may
      // hold its pause threshold plus what the sockets buffer, far below 64
      // MiB.
      const taken = r.notes[0];
      expect(taken).toBeGreaterThan(0);
      expect(taken).toBeLessThan(24 * MB);
    });

test(
    'a box that closes while the origin is not reading ends the relay, ' +
        'closed by the box',
    async () => {
      const work = workDir();
      const host = 'ws-stallclose.test';
      const o = await wsOrigin(work, host, 'stall');
      // More than the origin's sockets take before the engine's writes block,
      // less than the engine queues before it pauses the box (about 8 MiB in
      // all here), so the engine sees the box close. The hold puts the close
      // after the engine has started waiting on the origin.
      const sent = 6 * MB;
      const r = await box(
          work, {
            host,
            port: o.port,
            chain: WINDOW,
            handshake: handshake(host),
            steps: [
              ['blast', sent],
              ['blasted'],
              ['hold', 300],
              ['end'],
              ['hold', 1500],
            ],
          },
          o.ca);

      expect(r.waits).toEqual(['ok', 'ok']);
      expect(statusLine(r.head)).toBe('HTTP/1.1 101 Switching Protocols');
      // The child's exit would close everything, and the ledger entry is
      // written only by the engine's own close, so its presence shows the
      // relay ended.
      const closes = entries(r.ledger, 'upgrade-close')
                         .map((e) => [e.host, e.closedBy, e.bytesUp]);
      expect(closes).toEqual([[host, 'box', sent]]);
    });

test(
    'a long transfer to a slow origin does not collect listeners per blocked ' +
        'write',
    async () => {
      const work = workDir();
      const host = 'ws-slow.test';
      const o = await wsOrigin(work, host, 'slow');
      const r = await box(
          work, {
            host,
            port: o.port,
            chain: WINDOW,
            handshake: handshake(host),
            steps: [['blast', 16 * MB], ['hold', 2500]],
          },
          o.ca);

      expect(statusLine(r.head)).toBe('HTTP/1.1 101 Switching Protocols');
      // The anchor: the origin read far more than any socket buffers, so the
      // engine's writes to it blocked and drained many times.
      expect(o.switchedBytes.n).toBeGreaterThan(8 * MB);
      expect(r.maxListeners).toBeLessThan(10);
    });

test(
    'a box held back by an origin that stops reading is closed once the ' +
        'stall limit passes, even after the box closes',
    async () => {
      const work = workDir();
      const host = 'ws-stalllimit.test';
      const o = await wsOrigin(work, host, 'stall');
      // Far more than the engine queues before it pauses the box, so the
      // box's close sits behind bytes the engine never takes. Without a stall
      // limit the relay would wait on the origin until the child exits.
      const r = await box(
          work, {
            host,
            port: o.port,
            chain: WINDOW,
            handshake: handshake(host),
            engine: {upgradeStallMs: 500},
            steps: [['blast', 64 * MB], ['hold', 300], ['end'], ['wait-close']],
          },
          o.ca);

      expect(statusLine(r.head)).toBe('HTTP/1.1 101 Switching Protocols');
      // The box saw the engine close within its 3 s wait, well before its
      // exit.
      expect(r.waits).toEqual(['ok', 'closed']);
      const closes = entries(r.ledger, 'upgrade-close');
      expect(closes.map((e) => [e.host, e.closedBy])).toEqual([
        [host, 'stall'],
      ]);
      expect(closes[0].bytesUp).toBeGreaterThan(0);
      expect(closes[0].bytesDown).toBe(0);
    });

test(
    'an upgraded connection with no traffic outlives the stall limit and ' +
        'still carries frames',
    async () => {
      const work = workDir();
      const host = 'ws-idle.test';
      const o = await wsOrigin(work, host);
      const steps: Step[] = [
        ['send', boxFrame('one')],
        ['read', originFrameLength('echo:one')],
        ['hold', 1500],
        ['send', boxFrame('two')],
        ['read', originFrameLength('echo:two')],
      ];
      const r = await box(
          work, {
            host,
            port: o.port,
            chain: WINDOW,
            handshake: handshake(host),
            engine: {upgradeStallMs: 300},
            steps,
          },
          o.ca);

      expect(r.waits).toEqual(['ok', 'ok', 'ok']);
      expect(o.frames).toEqual(['one', 'two']);
      expect(unframe(Buffer.from(r.after, 'latin1')).texts).toEqual([
        'echo:one',
        'echo:two',
      ]);
      expect(entries(r.ledger, 'upgrade-close')).toEqual([]);
    });

/** A TLS origin that answers each head with `answer` and notes its close. */
async function scriptedOrigin(
    work: string, host: string, answer: (head: string) => string,
    end: boolean) {
  ensureCA(join(work, 'origin-ca'));
  const leaf = await leafFor(join(work, 'origin-ca'), host);
  const seen = {raw: '', answeredAt: 0, closedAt: 0};
  const server = tls.createServer({cert: leaf.cert, key: leaf.key}, (s) => {
    s.on('error', () => {});
    s.on('close', () => {
      seen.closedAt = Date.now();
    });
    s.on('data', (d: Buffer) => {
      seen.raw += d.toString('latin1');
      if (seen.answeredAt || !seen.raw.includes('\r\n\r\n')) {
        return;
      }
      seen.answeredAt = Date.now();
      const out = answer(seen.raw);
      if (end) {
        s.end(out);
      } else {
        s.write(out);
      }
    });
  });
  server.on('tlsClientError', () => {});
  const port = await listen(server);
  cleanups.push(() => {
    server.close();
  });
  return {port, seen, ca: join(work, 'origin-ca', 'ca.crt')};
}

test(
    'a POST that carries Upgrade headers is not an upgrade, so its body ' +
        'still passes onRequestChunk',
    async () => {
      const work = workDir();
      const host = 'ws-post.test';
      const o = await scriptedOrigin(
          work, host,
          () => 'HTTP/1.1 200 OK\r\ncontent-length: 2\r\n' +
              'connection: close\r\n\r\nok',
          true);
      const mod = moduleFile(work, 'dlp', `{
    onRequestChunk(c) {
      if (c && c.toString('latin1').includes('SECRET')) {
        throw new Error('dlp');
      }
    },
  }`);
      const body = 'SECRET-DATA';
      const chain =
          [{tls: 'terminate'}, {name: 'dlp', module: mod}, {tls: 'originate'}];
      const r = await box(
          work, {
            host,
            port: o.port,
            chain,
            handshake: `POST /upload HTTP/1.1\r\nHost: ${host}\r\n` +
                'Connection: Upgrade\r\nUpgrade: x\r\n' +
                `Content-Length: ${body.length}\r\n\r\n${body}`,
            steps: [['wait-close']],
          },
          o.ca);

      expect(r.head).toBe('HTTP/1.1 502 Bad Gateway');
      expect(o.seen.raw).not.toContain('SECRET');
      expect(entries(r.ledger, 'upgrade')).toEqual([]);
    });

test(
    'an upgrade the origin answers without switching does not keep the ' +
        'origin connection open',
    async () => {
      const work = workDir();
      const host = 'ws-keepalive.test';
      const o = await scriptedOrigin(
          work, host, () => 'HTTP/1.1 200 OK\r\ncontent-length: 2\r\n\r\nok',
          false);
      const r = await box(
          work, {
            host,
            port: o.port,
            chain: WINDOW,
            handshake: handshake(host),
            steps: [['hold', 1500]],
          },
          o.ca);

      expect(statusLine(r.head)).toBe('HTTP/1.1 200');
      expect(o.seen.closedAt).toBeGreaterThan(0);
      expect(o.seen.closedAt).toBeLessThan(r.exitingAt);
    });

for (const switched of [true, false]) {
  test(
      'a set-cookie a module rewrote reaches the box as it wrote it ' +
          `(${switched ? '101' : '200'})`,
      async () => {
        const work = workDir();
        const host = switched ? 'ws-cookie.test' : 'ws-cookie-200.test';
        const o = await scriptedOrigin(
            work, host,
            (head) => switched ?
                'HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n' +
                    'Connection: Upgrade\r\nSet-Cookie: session=ORIGIN\r\n' +
                    'Sec-WebSocket-Accept: ' +
                    `${accept(headerOf(head, 'sec-websocket-key'))}\r\n\r\n` :
                'HTTP/1.1 200 OK\r\nSet-Cookie: session=ORIGIN\r\n' +
                    'content-length: 2\r\nconnection: close\r\n\r\nok',
            !switched);
        const mod = moduleFile(work, 'cookie', `{
    onResponse(head) {
      delete head.headers['set-cookie'];
      return {headers: {'set-cookie': 'session=REDACTED'}};
    },
  }`);
        const chain = [
          {tls: 'terminate'},
          {name: 'cookie', module: mod},
          {tls: 'originate'},
        ];
        const r = await box(
            work, {
              host,
              port: o.port,
              chain,
              handshake: handshake(host),
              steps: [['hold', 300]],
            },
            o.ca);

        expect(r.head).toContain('set-cookie: session=REDACTED');
        expect(r.head).not.toContain('ORIGIN');
      });
}
