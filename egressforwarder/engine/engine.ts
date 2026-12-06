/**
 * @fileoverview The dabs proxy engine: one in-process Bun program per box that
 * runs a recipe's egress policy and (optional) HTTP content chain. The box's
 * egress is pointed at this engine's unix socket (HTTP-proxy protocol). Three
 * layers:
 *
 * - POLICY (protocol-agnostic): the engine checks the CONNECT host against the
 *   recipe's allow/deny patterns, on the plaintext host:port, BEFORE any
 *   tunnel, for every protocol. A denied host gets 403; an allowed host is
 *   tunneled. This is not a hook: it is engine-native and cannot be skipped.
 * - CONNECTION (protocol-agnostic): a module hop OUTSIDE any tls window acts
 *   on the connection, not its content. After the static gate ALLOWS a
 *   host:port, each such hop's `onConnect` may refuse it. Narrowing only: the
 *   static gate has already run, so a hop is never asked about a host the
 *   recipe denies, and a hook can never widen the recipe's policy.
 * - CONTENT (HTTP/1.1 only): inside a `tls: terminate` … `tls: originate`
 *   window, the engine terminates TLS with a CA the box trusts and runs each
 *   module hook's four verbs on the DECRYPTED HTTP/1.1 stream: streaming,
 *   never buffering. Non-HTTP traffic inside a terminate window (h2, a raw
 *   protocol) is re-originated untouched (a transparent tunnel), so
 *   terminating a domain never costs the box its other protocols to it.
 *   A WebSocket handshake (or any HTTP/1.1 Upgrade) is one request: the
 *   request hooks see its head, and the response hooks see the origin's
 *   answer. When the origin answers 101 Switching Protocols, the engine
 *   writes the 101 to the box and then copies bytes both ways untouched
 *   until either side closes. onRequestChunk and onResponseChunk never see
 *   those bytes, because they are frames of another protocol, not an HTTP
 *   body. Any other answer is relayed as a normal response. A switched
 *   connection with no traffic stays open for as long as both sides keep
 *   it. When the origin stops reading while the box still has bytes for it,
 *   the engine closes both sides once it has waited UPGRADE_STALL_MS for the
 *   origin to take them.
 *
 * Under all three, every connection the engine opens is to an address it has
 * checked: no loopback, private, link-local or other local address, and none
 * on a network of the host's interfaces (see the ADDRESS section).
 *
 * The no-buffering rule: request and response bodies flow through chunk by
 * chunk, so a stream stays a stream and the wire framing/timing is preserved.
 * A hook that needs whole-body context accumulates it ITSELF across chunks.
 *
 * The four content verbs (all fields plain JSON/Buffer; a hook never touches a
 * socket), each given a per-request scratch `ctx`:
 *
 *     onRequest({host,port,method,path,headers}, ctx)
 *       → nothing / {headers}: edit request headers, continue
 *       → {action:"respond", status?, headers?, body?}: answer here, break
 *         the chain
 *       → {action:"deny", status?, headers?, body?}: refuse
 *     onRequestChunk(chunk|null, ctx)  → Buffer|string|null|void
 *       each request body chunk (null = EOF/flush). Return bytes to REPLACE
 *       the chunk, or nothing to pass it through unchanged.
 *     onResponse({host,status,headers}, ctx)  → nothing / {status?, headers?}
 *     onResponseChunk(chunk|null, ctx)  → Buffer|string|null|void
 *       each response body chunk (null = EOF/flush); transform or observe.
 *
 * The connection verb, on a hop outside any tls window, with a per-connection
 * scratch `ctx`:
 *
 *     onConnect({host,port}, ctx)
 *       → nothing / {action:"allow"}   let the connection through
 *       → {action:"deny", reason?}     refuse it (the box gets 403)
 *
 * Request hooks run chain order (box→internet); response hooks run REVERSE
 * (internet→box), so a box-side hook is the last to touch a response.
 * onConnect runs chain order, and the first deny wins.
 */

import * as net from 'node:net';
import * as tls from 'node:tls';
import * as http from 'node:http';
import * as https from 'node:https';
import * as dns from 'node:dns';
import * as os from 'node:os';
import {
  appendFileSync,
  copyFileSync,
  existsSync,
  mkdirSync,
  unlinkSync,
} from 'node:fs';

/**
 * Appends a JSON line to the connection ledger (DABS_CONNECT_LOG). It is
 * module-level so the streaming path (serveHTTP/writeResponse) can record an
 * upstream response head or a stream error at a known path. Otherwise a hung
 * or failed request leaves no trace but a warning in a temp engine.log.
 * start() wires it to the real sink; until then it is a no-op.
 */
let logEvent: (o: object) => void = () => {};

type Json = Record<string, unknown>;

/** A request head as the content hooks see it. */
interface RequestHead {
  host: string;
  port: number;
  method: string;
  path: string;
  headers: Record<string, string>;
}

/** A response head as the content hooks see it. */
interface ResponseHead {
  host: string;
  status: number;
  headers: Record<string, string>;
}

/** The destination onConnect is asked about. */
interface ConnectTarget {
  host: string;
  port: number;
}

type ChunkResult = Buffer | string | null | undefined | void;
type HookResult = Promise<Json | void> | Json | void;
type ChunkHookResult = Promise<ChunkResult> | ChunkResult;

/** The hooks a module's factory returns. Every verb is optional. */
interface Handler {
  onConnect?(target: ConnectTarget, ctx: Json): HookResult;
  onRequest?(head: RequestHead, ctx: Json): HookResult;
  onRequestChunk?(chunk: Buffer | null, ctx: Json): ChunkHookResult;
  onResponse?(head: ResponseHead, ctx: Json): HookResult;
  onResponseChunk?(chunk: Buffer | null, ctx: Json): ChunkHookResult;
}

/** One chain entry as the config gives it: a tls directive or a module. */
interface HopConfig {
  name?: string;
  tls?: string;
  domains?: string[];
  failOpen?: boolean;
  module?: string;
  config?: Json;
}

/** The engine's config, read from the JSON file the CLI is given. */
interface EngineConfig {
  socket: string;
  caDir: string;
  allow?: string[];
  deny?: string[];
  chain: HopConfig[];
  /**
   * Addresses or CIDR prefixes the engine may dial although refusedAddress
   * refuses them (see the ADDRESS section). Absent, the engine reads
   * DABS_EGRESS_ALLOW_LOCAL.
   */
  allowLocal?: string[];
  /**
   * Replaces the system resolver. Only a caller of start() can pass it, since
   * JSON cannot carry a function.
   */
  resolve?: Resolve;
  /**
   * Replaces hostNetworks, which reads the networks of this host's
   * interfaces. The engine calls it on every address check. Like resolve,
   * only a caller of start() can pass it.
   */
  networks?: Networks;
  /**
   * Replaces net.connect for the direct-mode dial of one address. For tests.
   */
  connect?: Connect;
  /** Replaces CONNECT_ATTEMPT_MS. For tests. */
  connectTimeoutMs?: number;
  /** Replaces HELLO_WAIT_MS. For tests. */
  helloTimeoutMs?: number;
  /** Replaces UPGRADE_STALL_MS. For tests. */
  upgradeStallMs?: number;
  /**
   * An HTTP proxy URL every destination is reached through (see
   * parseUpstream). Absent, the engine reads DABS_UPSTREAM_PROXY.
   */
  upstream?: string;
}

/** One chain entry after boot, with its module loaded. */
interface Hop {
  name: string;
  kind: 'tls-terminate' | 'tls-originate' | 'module';
  handler?: Handler;
  domains?: string[];
  failOpen?: boolean;
}

// Certs: a CA (minted once) and a per-host leaf signed by it, cached.

/**
 * Runs openssl and throws on a non-zero exit. A swallowed failure would cache
 * an empty cert and break TLS termination for that host with no trace.
 */
function runOpenssl(args: string[]) {
  const r = Bun.spawnSync(['openssl', ...args]);
  if (r.exitCode !== 0) {
    const stderr = Buffer.from(r.stderr ?? []).toString().trim();
    const msg = `openssl ${args[0]} failed (exit ${r.exitCode}): ${stderr}`;
    console.error(`warning: ${msg}`);
    throw new Error(msg);
  }
  return r;
}

/**
 * Mints the CA in dir unless it is there, and publishes its public cert in
 * dir/pub.
 */
export function ensureCA(dir: string) {
  mkdirSync(dir, {recursive: true});
  if (!existsSync(`${dir}/ca.crt`)) {
    runOpenssl(['genrsa', '-out', `${dir}/ca.key`, '2048']);
    runOpenssl([
      'req', '-x509', '-new', '-nodes', '-key', `${dir}/ca.key`, '-sha256',
      '-days', '3650', '-out', `${dir}/ca.crt`, '-subj', '/CN=dabs proxy CA',
    ]);
  }
  // Publish ONLY the public cert into a directory of its own. A driver mounts
  // that directory into the box (the apple micro-VM cannot bind a single
  // file), so the box trusts the CA without the private key (ca.key stays out
  // of pub/).
  mkdirSync(`${dir}/pub`, {recursive: true});
  copyFileSync(`${dir}/ca.crt`, `${dir}/pub/ca.crt`);
}

/** A leaf cert and its private key, both PEM. */
interface Leaf {
  cert: string;
  key: string;
}

const leafCache = new Map<string, Promise<Leaf>>();

/**
 * Returns the leaf for host, minting it on first use. The in-flight Promise
 * is memoized synchronously, so two concurrent first contacts to the same
 * host share ONE mint. Otherwise both would run openssl against the same base
 * path and interleave, and the first connection could be served a
 * half-written cert (no SAN, so the client rejects it).
 */
export function leafFor(dir: string, host: string): Promise<Leaf> {
  const cached = leafCache.get(host);
  if (cached) {
    return cached;
  }
  const p = mintLeaf(dir, host);
  // A failed mint must not poison the cache.
  p.catch(() => {
    leafCache.delete(host);
  });
  leafCache.set(host, p);
  return p;
}

/** Mints a leaf for host, signed by the CA in dir. */
async function mintLeaf(dir: string, host: string): Promise<Leaf> {
  const safeHost = host.replace(/[^a-zA-Z0-9.-]/g, '_').slice(0, 40);
  const base = `${dir}/leaf-${safeHost}-${Bun.hash(host).toString(36)}`;
  runOpenssl(['genrsa', '-out', `${base}.key`, '2048']);
  // A constant CN: X.509 CommonName caps at 64 chars, so a long host would
  // make openssl reject the CSR. Hostname matching lives in the SAN below
  // (which has no such limit), and modern TLS ignores CN when a SAN is
  // present.
  runOpenssl([
    'req', '-new', '-key', `${base}.key`, '-out', `${base}.csr`, '-subj',
    '/CN=dabs-leaf',
  ]);
  // A literal IP host needs an iPAddress SAN: a DNS SAN of "1.1.1.1" does not
  // match, and the client rejects the leaf. Otherwise it is a DNS name.
  const isIP = /^\d{1,3}(\.\d{1,3}){3}$/.test(host) || host.includes(':');
  const sanKind = isIP ? 'IP' : 'DNS';
  await Bun.write(
      `${base}.ext`,
      `subjectAltName=${sanKind}:${host}\nextendedKeyUsage=serverAuth\n`);
  runOpenssl([
    'x509', '-req', '-in', `${base}.csr`, '-CA', `${dir}/ca.crt`, '-CAkey',
    `${dir}/ca.key`, '-CAcreateserial', '-out', `${base}.crt`, '-days',
    '3650', '-sha256', '-extfile', `${base}.ext`,
  ]);
  return {
    cert: await Bun.file(`${base}.crt`).text(),
    key: await Bun.file(`${base}.key`).text(),
  };
}

// Policy: the engine-native CONNECT gate.

/**
 * Normalizes a host for policy. DNS names are case-insensitive and a trailing
 * dot is the same server, so it lowercases and strips it. Otherwise
 * "WWW.X.COM" or "www.x.com." would slip past a deny of "www.x.com". An IPv6
 * literal loses its brackets (`[::1]` from a CONNECT authority or a URL's
 * hostname): the host is bare everywhere after this, and serveHTTP puts the
 * brackets back in the Host header.
 */
function canonicalHost(host: string): string {
  return host.toLowerCase().replace(/^\[(.*)\]$/, '$1').replace(/\.+$/, '');
}

/**
 * Tests one canonical host against one pattern. Every policy surface (the
 * CONNECT gate AND the terminate scope) shares this one meaning of a pattern,
 * so a pattern never means two things depending on where it is written:
 *
 * - `*`: all hosts.
 * - `*.example.com`: subdomains only, NOT the apex.
 * - `example.com`: the apex AND every subdomain.
 */
export function matchHost(pattern: string, host: string): boolean {
  const p = pattern.toLowerCase();
  if (p === '*') {
    return true;
  }
  // ".example.com": subdomains only.
  if (p.startsWith('*.')) {
    return host.endsWith(p.slice(1));
  }
  // A bare pattern: the apex and its subdomains.
  return host === p || host.endsWith('.' + p);
}

/**
 * Turns allow/deny lists into a host→allowed predicate. Allow default-denies
 * the rest; deny default-allows it; neither means all allowed. The recipe
 * validator guarantees allow and deny are not both set.
 */
function compilePolicy(
    allow: string[], deny: string[]): (host: string) => boolean {
  if (allow.length) {
    return (host) => allow.some((p) => matchHost(p, host));
  }
  if (deny.length) {
    return (host) => !deny.some((p) => matchHost(p, host));
  }
  return () => true;
}

// ADDRESS: the engine dials no local or private address.
//
// Every connection the engine opens for a box is checked here first:
// resolveChecked resolves the name once and checks EVERY address with
// refusedAddress, and connectTo connects to one of those addresses, never to
// the name. A name with one public and one refused address is refused. A
// second lookup could answer differently from the one that was checked, so
// there is none.
//
// The check runs when a connection is opened, after the gate: a request a
// hook answers itself opens none, so it is never refused for its address. A
// CONNECT that will be tunneled is checked and connected before its 200, so
// the box can be told why with a 403, or a 502 when the connection fails.
//
// An operator can open given addresses with `allowLocal` in the config or
// DABS_EGRESS_ALLOW_LOCAL (comma-separated addresses or CIDR prefixes) in the
// engine's environment. dabs's own tests use it for upstreams they run on
// loopback. A box cannot set either.

/** An IP address as bytes: 4 for IPv4, 16 for IPv6. */
type IP = number[];

/** An address prefix: the first `bits` bits of `ip`. */
export interface Prefix {
  ip: IP;
  bits: number;
}

/**
 * Parses an IPv6 address (no brackets, no zone) into its eight 16-bit groups,
 * or returns null when it is not one. The URL parser does the validating: it
 * accepts every textual form (`::` compression, a dotted IPv4 tail, upper
 * case) and serializes all of them as compressed hex.
 */
function ipv6Groups(addr: string): number[] | null {
  let c: string;
  try {
    c = new URL(`http://[${addr}]/`).hostname.slice(1, -1);
  } catch {
    return null;
  }
  const halves = c.split('::');
  if (halves.length > 2) {
    return null;
  }
  const head = halves[0] ? halves[0].split(':') : [];
  const tail = halves.length === 2 && halves[1] ? halves[1].split(':') : [];
  const fill = halves.length === 2 ? 8 - head.length - tail.length : 0;
  // The URL parser wrote every group in hex, and a NaN fails the range check
  // below.
  const zeros = Array.from<string>({length: fill}).fill('0');
  const groups = [...head, ...zeros, ...tail].map((g) => parseInt(g, 16));
  return groups.length === 8 && groups.every((g) => g >= 0 && g <= 0xffff) ?
      groups :
      null;
}

/**
 * Reads an IPv4 or IPv6 address in its standard spelling, with or without
 * brackets, dropping an IPv6 zone. Anything else is null; see literalAddress
 * for the other IPv4 spellings.
 */
export function parseIP(s: string): IP | null {
  const h = s.replace(/^\[(.*)\]$/, '$1').replace(/%.*$/, '');
  switch (net.isIP(h)) {
    case 4:
      return h.split('.').map(Number);
    case 6: {
      const g = ipv6Groups(h);
      return g ? g.flatMap((x) => [x >> 8, x & 0xff]) : null;
    }
    default:
      return null;
  }
}

/**
 * Returns the address a host names when it is an IP literal in any spelling
 * the URL parser accepts (`127.1`, `2130706433`, `0x7f.0.0.1`,
 * `[::ffff:7f00:1]`), or null when it is a name.
 */
export function literalAddress(host: string): string | null {
  const h = host.replace(/^\[(.*)\]$/, '$1').replace(/%.*$/, '');
  if (net.isIP(h)) {
    return h;
  }
  if (h.includes(':')) {
    return null;
  }
  let norm: string;
  try {
    norm = new URL(`http://${h}/`).hostname;
  } catch {
    return null;
  }
  return net.isIPv4(norm) ? norm : null;
}

/** Writes ip in its standard textual form. */
function formatIP(ip: IP): string {
  if (ip.length === 4) {
    return ip.join('.');
  }
  const groups: string[] = [];
  for (let i = 0; i < 16; i += 2) {
    groups.push(((ip[i] << 8) | ip[i + 1]).toString(16));
  }
  return new URL(`http://[${groups.join(':')}]/`).hostname.slice(1, -1);
}

/**
 * Parses an address or a CIDR prefix. A bare address is a prefix of its full
 * length. Returns null when s is neither.
 */
export function parsePrefix(s: string): Prefix | null {
  const [addr, len, ...rest] = s.trim().split('/');
  if (rest.length) {
    return null;
  }
  const ip = parseIP(addr);
  if (!ip) {
    return null;
  }
  const max = ip.length * 8;
  if (len === undefined) {
    return {ip, bits: max};
  }
  if (!/^\d+$/.test(len) || Number(len) > max) {
    return null;
  }
  return {ip, bits: Number(len)};
}

/** Reports whether ip is inside prefix p. */
function inPrefix(p: Prefix, ip: IP): boolean {
  if (p.ip.length !== ip.length) {
    return false;
  }
  for (let bit = 0; bit < p.bits; bit += 8) {
    const n = Math.min(8, p.bits - bit);
    const mask = (0xff << (8 - n)) & 0xff;
    if ((p.ip[bit / 8] & mask) !== (ip[bit / 8] & mask)) {
      return false;
    }
  }
  return true;
}

/** Turns an IPv4-mapped IPv6 address (::ffff:a.b.c.d) into its IPv4 address. */
function unmap(ip: IP): IP {
  if (ip.length === 16 && ip.slice(0, 10).every((b) => b === 0) &&
      ip[10] === 0xff && ip[11] === 0xff) {
    return ip.slice(12);
  }
  return ip;
}

/** Parses a prefix written in this file. */
function prefix(s: string): Prefix {
  // Every caller passes a literal from the tables below, and each one parses.
  return parsePrefix(s)!;
}

/**
 * The ranges the engine never dials, each with the words a refusal names it
 * by.
 */
const REFUSED_RANGES: Array<[Prefix, string]> = [
  [prefix('0.0.0.0/8'), 'an address of this network (0.0.0.0/8)'],
  [prefix('10.0.0.0/8'), 'a private address (10.0.0.0/8)'],
  [
    prefix('100.64.0.0/10'),
    'a shared address (100.64.0.0/10, carrier NAT and tailnets)',
  ],
  [prefix('127.0.0.0/8'), 'a loopback address'],
  [
    prefix('169.254.0.0/16'),
    'a link-local address (169.254.0.0/16, cloud metadata among them)',
  ],
  [prefix('172.16.0.0/12'), 'a private address (172.16.0.0/12)'],
  [prefix('192.0.0.0/24'), 'an IETF protocol address (192.0.0.0/24)'],
  [prefix('192.168.0.0/16'), 'a private address (192.168.0.0/16)'],
  [prefix('198.18.0.0/15'), 'a benchmarking address (198.18.0.0/15)'],
  [prefix('224.0.0.0/4'), 'a multicast address'],
  [
    prefix('240.0.0.0/4'),
    'a reserved address (240.0.0.0/4, broadcast among them)',
  ],
  [prefix('::/128'), 'the unspecified address'],
  [prefix('::1/128'), 'a loopback address'],
  [prefix('::/96'), 'an IPv4-compatible address (::/96)'],
  [prefix('::ffff:0:0:0/96'), 'an IPv4-translated address (::ffff:0:0:0/96)'],
  [prefix('64:ff9b:1::/48'), 'a local-use NAT64 address (64:ff9b:1::/48)'],
  [prefix('100::/64'), 'a discard address (100::/64)'],
  [prefix('2001::/32'), 'a Teredo address (2001::/32)'],
  [prefix('fc00::/7'), 'a unique local address (fc00::/7)'],
  [prefix('fe80::/10'), 'a link-local address'],
  [prefix('fec0::/10'), 'a site-local address (fec0::/10)'],
  [prefix('ff00::/8'), 'a multicast address'],
];

// The IPv6 ranges that carry an IPv4 address, checked as that address.
/** NAT64: the IPv4 address is the last 4 bytes. */
const NAT64 = prefix('64:ff9b::/96');
/** 6to4: the IPv4 address is bytes 2 to 5. */
const SIX_TO_FOUR = prefix('2002::/16');

/**
 * Lists the networks this host's interfaces are on, or returns null when
 * they cannot be read. hostNetworks reads them from the system; the engine
 * uses it unless its config gives another.
 */
export type Networks = () => Prefix[] | null;

/** Reads the networks of this host's interfaces from the system. */
export const hostNetworks: Networks = () => {
  try {
    const out: Prefix[] = [];
    for (const list of Object.values(os.networkInterfaces())) {
      for (const a of list ?? []) {
        const p = a.cidr ? parsePrefix(a.cidr) : parsePrefix(a.address);
        if (p) {
          out.push(p);
        }
      }
    }
    return out;
  } catch {
    return null;
  }
};

/**
 * Returns why the engine may not dial ip, or "" when it may. It refuses
 * loopback, unspecified, private (RFC 1918), shared, benchmarking, link-local,
 * multicast, reserved and unique local ranges; IPv6 forms that carry an IPv4
 * address (IPv4-mapped is checked as that address, NAT64 and 6to4 as the
 * address inside, IPv4-compatible, IPv4-translated, local-use NAT64 and
 * Teredo are refused whole); and any address on a network of `networks`, the
 * networks of the host's own interfaces. When those could not be read (null),
 * every address is refused.
 */
export function refusedAddress(ip: IP, networks: Prefix[] | null): string {
  const addr = unmap(ip);
  if (addr.length === 16) {
    if (inPrefix(NAT64, addr)) {
      const v4 = addr.slice(12);
      const why = refusedAddress(v4, networks);
      if (why) {
        return `a NAT64 address of ${formatIP(v4)}, ${why}`;
      }
    } else if (inPrefix(SIX_TO_FOUR, addr)) {
      const v4 = addr.slice(2, 6);
      const why = refusedAddress(v4, networks);
      if (why) {
        return `a 6to4 address of ${formatIP(v4)}, ${why}`;
      }
    }
  }
  for (const [p, why] of REFUSED_RANGES) {
    if (inPrefix(p, addr)) {
      return why;
    }
  }
  if (networks === null) {
    return "unknown: this host's interfaces could not be read";
  }
  for (const n of networks) {
    if (inPrefix(n, addr)) {
      return `on ${formatIP(n.ip)}/${n.bits}, ` +
          "a network of this host's interfaces";
    }
  }
  return '';
}

/**
 * Reads the operator's opt-in: addresses or CIDR prefixes, as a list or one
 * comma-separated string. A malformed entry throws, so the engine refuses to
 * boot rather than open more or less than was meant.
 */
export function parseAllowLocal(
    value: string[] | string | undefined): Prefix[] {
  const items = Array.isArray(value) ? value : (value ?? '').split(',');
  const out: Prefix[] = [];
  for (const raw of items) {
    const s = raw.trim();
    if (!s) {
      continue;
    }
    const p = parsePrefix(s);
    if (!p) {
      throw new Error(`allowLocal: ${JSON.stringify(s)} ` +
          'is not an IP address or CIDR prefix');
    }
    // An IPv4-mapped entry is stored as the IPv4 prefix it names.
    const ip = unmap(p.ip);
    const bits = ip.length === p.ip.length ? p.bits : Math.max(0, p.bits - 96);
    out.push({ip, bits});
  }
  return out;
}

/**
 * A connection the engine's address check would not open. The box gets a 403
 * with the reason in REFUSED_HEADER.
 */
export class EgressRefused extends Error {
  /**
   * @param reason Why the connection was refused.
   * @param address The refused address, for the ledger.
   */
  constructor(reason: string, readonly address?: string) {
    super(reason);
  }
}

/**
 * A connection the engine tried to open and could not: the name did not
 * resolve, or no address answered. The box gets a 502 with the reason in
 * FAILED_HEADER, so a client can tell it from a refusal.
 */
export class EgressFailed extends Error {}

/**
 * The header that carries a refusal's reason, one line, so `curl -v` shows it
 * for a CONNECT whose body curl does not print.
 */
export const REFUSED_HEADER = 'X-Dabs-Egress-Refused';

/** The header that carries a failure's reason, like REFUSED_HEADER. */
export const FAILED_HEADER = 'X-Dabs-Egress-Failed';

/** The end of every refusal of a local or private address. */
const REFUSAL_SUFFIX =
    'egress never reaches this host, its networks or a private range';

/** Makes s safe to write as one header value: trimmed, no control bytes. */
function headerLine(s: string): string {
  return s.trim().replace(/[\x00-\x1f\x7f]/g, ' ');
}

/**
 * Returns a complete HTTP response for a connection the engine did not open:
 * a 403 for an EgressRefused, the upstream's own answer for an
 * UpstreamAnswered, and a 502 for anything else.
 */
export function egressResponse(e: unknown): Buffer {
  if (e instanceof UpstreamAnswered) {
    // A 407 asks for credentials for the upstream, which the box does not
    // hold and this engine does not ask for, so the box gets a 502.
    const [status, text] = e.status === 407 ?
        [502, 'Bad Gateway'] :
        [e.status, e.statusText || 'Error'];
    let head = `HTTP/1.1 ${status} ${text}\r\n`;
    for (const [k, v] of e.headers) {
      head += `${k}: ${headerLine(v)}\r\n`;
    }
    const hasReason =
        e.headers.some(([k]) => k === REFUSED_HEADER || k === FAILED_HEADER);
    if (!hasReason) {
      head += `${FAILED_HEADER}: ${headerLine(e.message)}\r\n`;
    }
    head += `Content-Length: ${e.body.length}\r\nConnection: close\r\n\r\n`;
    return Buffer.concat([Buffer.from(head, 'latin1'), e.body]);
  }
  const reason = ((e as Error)?.message ?? String(e)).trim();
  const body = reason + '\n';
  const textPlain = 'Content-Type: text/plain; charset=utf-8\r\n';
  const head = e instanceof EgressRefused ?
      `403 Forbidden\r\n${textPlain}${REFUSED_HEADER}: ${headerLine(reason)}` :
      `502 Bad Gateway\r\n${textPlain}${FAILED_HEADER}: ${headerLine(reason)}`;
  return Buffer.from(
      `HTTP/1.1 ${head}\r\nContent-Length: ${Buffer.byteLength(body)}\r\n` +
      `Connection: close\r\n\r\n${body}`);
}

/** Looks a name up and returns every address it has. */
export type Resolve = (host: string) => Promise<string[]>;

const systemResolve: Resolve = async (host) =>
    (await dns.promises.lookup(host, {all: true, verbatim: true}))
        .map((a) => a.address);

/** Opens a connection for a box. proto names the proxy path, for the ledger. */
type Dial = (host: string, port: number, proto: string) => Promise<net.Socket>;

/**
 * Returns why addr may not be dialled, or "" when it may. An address inside
 * an allowLocal prefix may always be dialled.
 */
function checkAddress(
    addr: string, allowLocal: Prefix[], networks: Prefix[] | null): string {
  const ip = parseIP(addr);
  if (!ip) {
    return 'not an IP address';
  }
  if (allowLocal.some((p) => inPrefix(p, unmap(ip)))) {
    return '';
  }
  return refusedAddress(ip, networks);
}

/**
 * Returns the addresses host may be dialled at. Throws an EgressRefused when
 * any address is refused, or an EgressFailed when there is none.
 */
async function resolveChecked(
    host: string, allowLocal: Prefix[], resolve: Resolve,
    networks: Networks): Promise<string[]> {
  const lit = literalAddress(host);
  let addrs: string[];
  if (lit) {
    addrs = [lit];
  } else {
    try {
      addrs = await resolve(host);
    } catch (e) {
      throw new EgressFailed(
          `looking up ${host}: ${(e as Error)?.message ?? e}`);
    }
  }
  if (!addrs.length) {
    throw new EgressFailed(`${host} has no address`);
  }
  const nets = networks();
  for (const a of addrs) {
    const why = checkAddress(a, allowLocal, nets);
    if (why) {
      throw new EgressRefused(`${host} is ${a}, ${why}; ${REFUSAL_SUFFIX}`, a);
    }
  }
  return addrs;
}

/** Opens a TCP connection to one address. */
export type Connect = (address: string, port: number) => net.Socket;

const systemConnect: Connect = (address, port) =>
    net.connect({host: address, port});

/**
 * How long connectTo waits on one address before it gives up on it and tries
 * the next.
 */
export const CONNECT_ATTEMPT_MS = 5_000;

/**
 * How long a switched connection waits for its origin to take bytes the box
 * sent. When it runs out, the engine closes both sides, because the box is
 * held back meanwhile and its close cannot be seen. It does not bound
 * idleness: a connection with nothing to send waits on no timer.
 */
export const UPGRADE_STALL_MS = 60_000;

/**
 * Connects to the first address that answers. An address that neither
 * connects nor fails within timeoutMs counts as failed, so one silent address
 * does not hold up the rest.
 */
function connectTo(
    addrs: string[], port: number, host: string, connect: Connect,
    timeoutMs: number): Promise<net.Socket> {
  return new Promise((resolve, reject) => {
    const failures: string[] = [];
    const attempt = (i: number) => {
      if (i >= addrs.length) {
        const why = failures.join('; ');
        reject(new EgressFailed(`connecting to ${host}: ${why}`));
        return;
      }
      const sock = connect(addrs[i], port);
      const giveUp = (why: string) => {
        clearTimeout(timer);
        sock.removeListener('connect', onConnect);
        sock.removeListener('error', onError);
        sock.on('error', () => {});
        sock.destroy();
        failures.push(`${addrs[i]}: ${why}`);
        attempt(i + 1);
      };
      const onError = (e: Error) => giveUp(e.message);
      const onConnect = () => {
        clearTimeout(timer);
        sock.removeListener('error', onError);
        // The caller adds its own; this keeps an early error from throwing.
        sock.on('error', () => {});
        resolve(sock);
      };
      const timer = setTimeout(
          () => giveUp(`no answer within ${timeoutMs} ms`), timeoutMs);
      sock.once('error', onError);
      sock.once('connect', onConnect);
    };
    attempt(0);
  });
}

// UPSTREAM: reaching every destination through another HTTP proxy.
//
// DABS_UPSTREAM_PROXY=http://host:port (or `upstream` in the config) makes the
// engine reach every allowed destination with a CONNECT through that proxy,
// and never dial the network itself. It is for a host whose only way out is
// another proxy: a dabs host inside a VM whose network is closed, reaching
// out through its parent's egress. A config `upstream` of "" means direct
// mode even when the variable is set.
//
// The gate is unchanged. The address check runs on what the engine can see
// without a lookup (upstreamTarget): an IP literal, in any spelling, is
// checked against the same table as in direct mode and sent to the upstream
// in its standard form; localhost and *.localhost are refused by name; a host
// with brackets or a colon that is not an IPv6 address is refused, since the
// upstream may read it some other way. Any other name goes to the upstream
// unresolved: in this mode the engine has no network to look names up on, so
// a name that RESOLVES to a local address is for the upstream to refuse, the
// way this engine does in direct mode. The upstream is the one address the
// engine dials on its own behalf, and a box cannot reach it by naming it,
// since no target is dialed locally.
//
// With an upstream the engine must not see HTTP_PROXY, HTTPS_PROXY,
// ALL_PROXY or their lowercase forms. It inherits the environment of the
// process that runs dabs, and bun's fetch and node:http honour them, so a
// module hop that made a request of its own would leave through that proxy
// instead of the upstream. bun reads them once at start (measured on bun
// 1.4.2), so engine.go starts the engine without them (engineEnv). The
// engine also deletes them from process.env, for module code and child
// processes that read them later.

/** The upstream proxy's address. */
export interface Upstream {
  host: string;
  port: number;
}

/** What the engine deletes from its environment in upstream mode. */
export const PROXY_ENV = [
  'HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'http_proxy', 'https_proxy',
  'all_proxy',
];

/**
 * How long dialUpstream waits for the upstream to accept the connection and
 * answer the CONNECT.
 */
export const UPSTREAM_ANSWER_MS = 30_000;

/**
 * Reads the upstream setting. Empty or absent is direct mode. Anything else
 * must be a plain http:// URL with a host and nothing past the port; a
 * malformed value throws, so the engine refuses to boot rather than fall back
 * to dialing the network.
 */
export function parseUpstream(value: string | undefined): Upstream | null {
  const v = (value ?? '').trim();
  if (v === '') {
    return null;
  }
  const named = `upstream proxy ${JSON.stringify(v)}`;
  let u: URL;
  try {
    u = new URL(v);
  } catch {
    throw new Error(`${named} is not a URL`);
  }
  if (u.protocol !== 'http:') {
    throw new Error(`${named}: only http:// is supported`);
  }
  if (u.username || u.password) {
    throw new Error(`${named}: credentials in the URL are not supported`);
  }
  if ((u.pathname && u.pathname !== '/') || u.search || u.hash) {
    throw new Error(`${named}: give only scheme, host and port`);
  }
  const host = u.hostname.replace(/^\[(.*)\]$/, '$1');
  if (host === '') {
    throw new Error(`${named} names no host`);
  }
  return {host, port: Number(u.port || 80)};
}

/**
 * Checks a destination the engine will hand to an upstream unresolved, and
 * returns the host to send: an IP literal in its standard form, or the name
 * as it was. Throws an EgressRefused for a refused address, a localhost name,
 * or a host that is neither a name nor an address. networks is as for
 * refusedAddress.
 */
export function upstreamTarget(
    host: string, allowLocal: Prefix[], networks: Prefix[] | null): string {
  const h = host.toLowerCase().replace(/^\[(.*)\]$/, '$1').replace(/\.+$/, '');
  const lit = literalAddress(h);
  if (lit) {
    const why = checkAddress(lit, allowLocal, networks);
    if (why) {
      throw new EgressRefused(
          `${host} is ${lit}, ${why}; ${REFUSAL_SUFFIX}`, lit);
    }
    return lit;
  }
  if (h === 'localhost' || h.endsWith('.localhost')) {
    throw new EgressRefused(`${host} names this host; ${REFUSAL_SUFFIX}`);
  }
  if (/^\[.*\]$/.test(host) || h.includes(':') || h.includes('%')) {
    throw new EgressRefused(`${host} is neither a host name nor an IP address`);
  }
  return h;
}

/** Writes host:port, with brackets around an IPv6 host. */
function authorityOf(host: string, port: number): string {
  return host.includes(':') ? `[${host}]:${port}` : `${host}:${port}`;
}

/**
 * A CONNECT the upstream answered with an error status. The box gets that
 * status, the headers in RELAYED_HEADERS and the body, so a refusal by an
 * upstream dabs engine reaches the box with its reason.
 */
export class UpstreamAnswered extends Error {
  constructor(
      reason: string, readonly status: number, readonly statusText: string,
      readonly headers: Array<[string, string]>, readonly body: Buffer) {
    super(reason);
  }
}

/**
 * The headers of an upstream's error answer that the box gets, spelled here
 * as they are written to the box.
 */
const RELAYED_HEADERS = ['Content-Type', REFUSED_HEADER, FAILED_HEADER];

/**
 * The cap on the body of an upstream's error answer that the box gets; the
 * rest is dropped.
 */
const MAX_RELAYED_BODY = 16384;

/** An upstream's error answer to a CONNECT, kept while its body arrives. */
interface UpstreamRefusal {
  line: string;
  status: number;
  statusText: string;
  headers: Record<string, string>;
  bodyStart: number;
  want: number;
}

/**
 * Opens a CONNECT tunnel to host:port through the upstream and resolves with
 * the socket once the upstream answers 200. A 4xx or 5xx answer rejects with
 * an UpstreamAnswered, once its Content-Length body (up to MAX_RELAYED_BODY)
 * has arrived or the upstream closed. Any other answer, a close before the
 * answer, an oversized head, or no answer within timeoutMs rejects with an
 * Error. host is bare (no brackets). The socket is handed over paused.
 */
export function dialUpstream(
    up: Upstream, host: string, port: number,
    timeoutMs = UPSTREAM_ANSWER_MS): Promise<net.Socket> {
  const authority = authorityOf(host, port);
  const upAuthority = authorityOf(up.host, up.port);
  return new Promise((resolve, reject) => {
    const sock = net.connect(up.port, up.host);
    let head: Buffer = Buffer.alloc(0);
    let settled = false;
    // Set once the upstream has answered with an error status; later reads
    // only collect its body.
    let refusal: UpstreamRefusal | null = null;
    const fail = (e: Error) => {
      if (settled) {
        return;
      }
      settled = true;
      clearTimeout(timer);
      sock.destroy();
      reject(e);
    };
    const relay = () => {
      // Every caller checks that refusal is set.
      const r = refusal!;
      const headers: Array<[string, string]> = [];
      for (const k of RELAYED_HEADERS) {
        const v = r.headers[k.toLowerCase()];
        if (v !== undefined) {
          headers.push([k, v]);
        }
      }
      const body =
          Buffer.from(head.subarray(r.bodyStart, r.bodyStart + r.want));
      fail(new UpstreamAnswered(
          `upstream proxy refused CONNECT ${authority}: ${r.line}`, r.status,
          r.statusText, headers, body));
    };
    const timer = setTimeout(() => {
      if (refusal) {
        relay();
      } else {
        fail(new Error(`upstream proxy ${upAuthority} did not answer ` +
            `CONNECT ${authority} within ${timeoutMs} ms`));
      }
    }, timeoutMs);
    const onError = (e: Error) => {
      if (refusal) {
        relay();
      } else {
        fail(new Error(`upstream proxy ${upAuthority}: ${e.message}`));
      }
    };
    const onClose = () => {
      if (refusal) {
        relay();
      } else {
        fail(new Error(
            `upstream proxy closed before answering CONNECT ${authority}`));
      }
    };
    const onData = (d: Buffer) => {
      head = Buffer.concat([head, d]);
      if (refusal) {
        if (head.length - refusal.bodyStart >= refusal.want) {
          relay();
        }
        return;
      }
      const end = head.indexOf('\r\n\r\n');
      if (end < 0) {
        if (head.length > 16384) {
          fail(new Error('upstream proxy sent more than 16 KiB without ' +
              `ending its answer to CONNECT ${authority}`));
        }
        return;
      }
      const {start: line, headers} = parseHeadLines(head.subarray(0, end));
      const m = line.match(/^HTTP\/1\.[01] (\d{3})(?: (.*))?$/);
      const status = m ? Number(m[1]) : 0;
      if (status >= 400 && status <= 599) {
        // Only a Content-Length body is read: a chunked one or one that ends
        // at close could keep the box waiting on an upstream that holds the
        // connection open.
        const hasLength = headers['transfer-encoding'] === undefined &&
            /^\d+$/.test(headers['content-length'] ?? '');
        const clen = hasLength ? Number(headers['content-length']) : 0;
        refusal = {
          line,
          status,
          statusText: (m?.[2] ?? '').replace(/[^\x20-\x7e]/g, ''),
          headers,
          bodyStart: end + 4,
          want: Math.min(clen, MAX_RELAYED_BODY),
        };
        if (head.length - refusal.bodyStart >= refusal.want) {
          relay();
        }
        return;
      }
      sock.removeListener('data', onData);
      sock.removeListener('error', onError);
      sock.removeListener('close', onClose);
      if (status !== 200) {
        fail(new Error(`upstream proxy refused CONNECT ${authority}: ${line}`));
        return;
      }
      settled = true;
      clearTimeout(timer);
      sock.pause();
      // The caller adds its own; this keeps an early error from throwing.
      sock.on('error', () => {});
      const rest = head.subarray(end + 4);
      if (rest.length) {
        sock.unshift(rest);
      }
      resolve(sock);
    };
    sock.on('error', onError);
    sock.on('close', onClose);
    sock.on('data', onData);
    sock.on('connect', () => {
      sock.write(`CONNECT ${authority} HTTP/1.1\r\nHost: ${authority}\r\n\r\n`);
    });
  });
}

// Chain: load module hooks at boot, and classify tls boundary directives.

/** What a module's default export is called as. */
type HandlerFactory = (config: Json) => unknown;

/** Loads the chain's module hooks and turns each entry into a Hop. */
async function resolveChain(chain: HopConfig[]): Promise<Hop[]> {
  const hops: Hop[] = [];
  for (const h of chain) {
    if (h.tls === 'terminate' || h.tls === 'originate') {
      hops.push({
        name: 'tls',
        kind: h.tls === 'terminate' ? 'tls-terminate' : 'tls-originate',
        domains: h.domains,
        failOpen: h.failOpen,
      });
      continue;
    }
    if (!h.module) {
      throw new Error(
          'proxy hop: a chain entry must be a tls directive or a module');
    }
    const mod = (await import(h.module)) as {default?: unknown};
    const factory = mod.default;
    if (typeof factory !== 'function') {
      throw new Error(`proxy module ${h.module}: default export must be a ` +
          'factory (config) => handler');
    }
    // factory is a function, checked above.
    const handler = (factory as HandlerFactory)(h.config ?? {});
    // A factory that returns a non-object (null, a number, undefined) would
    // become a silent pass-through with no hooks, while a bad default export
    // fails loudly. Fail closed here too: reject at boot rather than open
    // egress.
    if (!handler || typeof handler !== 'object') {
      const got = handler === null ? 'null' : typeof handler;
      throw new Error(`proxy module ${h.module}: factory must return a ` +
          `handler object, got ${got}`);
    }
    hops.push({
      name: h.name ?? h.module,
      kind: 'module',
      handler: handler as Handler,
    });
  }
  return hops;
}

/** The chain, classified at boot. */
interface ChainShape {
  /** The module hops inside a terminate…originate window. */
  contentHops: Hop[];
  /** The module hops outside any window that export onConnect. */
  connectHops: Hop[];
  /** Whether the chain terminates TLS, and so needs a CA. */
  terminates: boolean;
  /** Whether the chain originates, and so forwards upstream. */
  originates: boolean;
  /** The terminate window's domain scope; null means every host. */
  terminateDomains: string[] | null;
  /** The terminate hop's fail_open. */
  failOpen: boolean;
}

/**
 * Classifies the chain. contentHops is the subset of module hops inside a
 * terminate…originate window: only those see decrypted HTTP content.
 * connectHops is the subset OUTSIDE any window that exports onConnect: only
 * those are asked about a dialed host:port. It also reports whether the chain
 * terminates (needs a CA) and originates (forwards upstream), and the
 * terminate window's domain scope.
 */
function classify(hops: Hop[]): ChainShape {
  const contentHops: Hop[] = [];
  const connectHops: Hop[] = [];
  let inWindow = false;
  let terminates = false;
  let originates = false;
  let terminateDomains: string[] | null = null;
  let failOpen = false;
  for (const h of hops) {
    if (h.kind === 'tls-terminate') {
      inWindow = true;
      terminates = true;
      // An empty/absent list means "terminate every host"; a list scopes it.
      terminateDomains = h.domains && h.domains.length ?
          h.domains.map((d) => d.toLowerCase()) :
          null;
      // fail_open on the terminate hop: a host in scope we cannot intercept
      // is tunnelled instead of refused (default false = fail closed).
      failOpen = !!h.failOpen;
      continue;
    }
    if (h.kind === 'tls-originate') {
      inWindow = false;
      originates = true;
      continue;
    }
    if (inWindow) {
      contentHops.push(h);
      continue;
    }
    if (h.handler?.onConnect) {
      connectHops.push(h);
    }
    // The warning is about the CONTENT verbs, so it is owed to any hop
    // outside a window that exports one, including one whose onConnect does
    // run. Half a working handler is the case most likely to be mistaken for
    // a whole one.
    if (h.handler?.onRequest || h.handler?.onResponse ||
        h.handler?.onRequestChunk || h.handler?.onResponseChunk) {
      console.warn(
          `warning: proxy hook "${h.name}" is OUTSIDE a "tls: terminate" ` +
          'window — its content verbs will NOT run. Add "tls: terminate" ' +
          'before it to inspect content.');
    }
  }
  return {
    contentHops,
    connectHops,
    terminates,
    originates,
    terminateDomains,
    failOpen,
  };
}

/**
 * The bound on every hook call. Hooks are user code, so a hung hook must not
 * stall the box's egress forever: on timeout the call rejects and the caller
 * turns it into a clean refusal, never a hang. The budget assumes a LOCAL
 * hook (a lookup, a string swap); a hook doing its own network I/O will not
 * fit this contract.
 */
const HOOK_TIMEOUT_MS = 100;

/** Resolves as p does, or rejects when HOOK_TIMEOUT_MS passes first. */
function callHook<T>(p: Promise<T> | T): Promise<T> {
  return new Promise<T>((resolve, reject) => {
    const timer = setTimeout(() => {
      reject(new Error(`proxy hook exceeded ${HOOK_TIMEOUT_MS}ms`));
    }, HOOK_TIMEOUT_MS);
    Promise.resolve(p).then(
        (v) => {
          clearTimeout(timer);
          resolve(v);
        },
        (e) => {
          clearTimeout(timer);
          reject(e);
        });
  });
}

// CONNECTION tier: the module verdict on one dialed destination.

/** The verdict on one connection. A refusal names the hop and why. */
interface ConnectDecision {
  allowed: boolean;
  hop?: string;
  reason?: string;
}

/**
 * The cap on a refusal's reason. A reason is hook-supplied text landing in a
 * host-side file, one line per refused connection, and a box can retry as
 * often as it likes, so a hook must not be able to choose how many bytes a
 * denial costs the host.
 */
const MAX_REASON_CHARS = 200;

/** Cuts s to MAX_REASON_CHARS. */
function clampReason(s: string): string {
  if (s.length <= MAX_REASON_CHARS) {
    return s;
  }
  return s.slice(0, MAX_REASON_CHARS) + '…';
}

/** Returns a refusal by hop. */
function refuse(hop: string, reason: string): ConnectDecision {
  return {allowed: false, hop, reason: clampReason(reason)};
}

/**
 * Walks the outside-the-window module hops in chain order (box→internet) and
 * returns the first DENY, or an allow if every hop passed. The verdict is
 * narrowing only: the caller has already applied the static policy, and no
 * verdict here can turn a static deny into a reach.
 *
 * The tier fails closed. A hook that throws, exceeds the callHook bound, or
 * answers with anything but a well-formed verdict DENIES the connection: a
 * broken hook must not become an open door, and callHook's rejection keeps a
 * hung hook from stalling the dial forever.
 */
async function askConnectHops(
    connectHops: Hop[], host: string, port: number): Promise<ConnectDecision> {
  for (const hop of connectHops) {
    const fn = hop.handler?.onConnect;
    if (!fn) {
      continue;
    }
    let verdict: Json | void;
    try {
      verdict = await callHook(fn.call(hop.handler, {host, port}, {}));
    } catch (e) {
      const msg = (e as Error)?.message ?? e;
      return refuse(hop.name, `onConnect failed: ${msg}`);
    }
    if (verdict == null) {
      continue;
    }
    if (typeof verdict !== 'object') {
      return refuse(
          hop.name, `onConnect returned ${typeof verdict}, not a verdict`);
    }
    if (verdict.action === 'allow') {
      continue;
    }
    if (verdict.action === 'deny') {
      return refuse(hop.name, String(verdict.reason ?? 'denied'));
    }
    const action = JSON.stringify(verdict.action);
    return refuse(hop.name, `onConnect returned an unknown action: ${action}`);
  }
  return {allowed: true};
}

/**
 * Whether a ClientHello may carry Encrypted Client Hello. ECH hides the real
 * SNI, so the engine cannot verify the destination a connection actually
 * targets: a hole in the domain policy. false (the default) refuses any
 * ClientHello carrying the ECH extension.
 */
const ALLOW_ECH = false;

/**
 * Parses a buffered TLS ClientHello for the encrypted_client_hello extension
 * (0xfe0d). Best-effort: a malformed or non-handshake buffer is "no".
 */
export function helloHasECH(buf: Buffer): boolean {
  try {
    // Not a ClientHello record.
    if (buf.length < 43 || buf[0] !== 0x16 || buf[5] !== 0x01) {
      return false;
    }
    let p = 5 + 4; // TLS record header (5) + handshake header (4)
    p += 2 + 32; // client_version + random
    p += 1 + buf[p]; // session_id
    p += 2 + buf.readUInt16BE(p); // cipher_suites
    p += 1 + buf[p]; // compression_methods
    if (p + 2 > buf.length) {
      return false;
    }
    const extEnd = Math.min(p + 2 + buf.readUInt16BE(p), buf.length);
    p += 2;
    while (p + 4 <= extEnd) {
      const type = buf.readUInt16BE(p);
      if (type === 0xfe0d) {
        return true;
      }
      p += 4 + buf.readUInt16BE(p + 2);
    }
    return false;
  } catch {
    return false;
  }
}

/**
 * How long the engine waits for a box's first bytes after it answers a
 * CONNECT with 200. A tunneled connection is already open by then, so a box
 * that sends nothing would hold it open.
 */
export const HELLO_WAIT_MS = 10_000;

/** What firstChunk resolves with. */
type FirstChunk = Buffer | 'closed' | 'timeout';

/**
 * Resolves with the next data event from a socket (the client's ClientHello
 * after our CONNECT 200), "closed" if the socket closes first or is already
 * closed, and "timeout" if timeoutMs passes first. A socket that closed while
 * paused has already emitted close, so it is checked up front.
 */
export function firstChunk(
    sock: net.Socket, timeoutMs?: number): Promise<FirstChunk> {
  if (sock.destroyed) {
    return Promise.resolve('closed');
  }
  return new Promise((resolve) => {
    const finish = (r: FirstChunk) => {
      clearTimeout(timer);
      sock.removeListener('data', onData);
      sock.removeListener('close', onClose);
      resolve(r);
    };
    const onData = (d: Buffer) => finish(d);
    const onClose = () => finish('closed');
    const timer = timeoutMs === undefined ?
        undefined :
        setTimeout(() => finish('timeout'), timeoutMs);
    sock.once('data', onData);
    sock.once('close', onClose);
  });
}

// Streaming reader: pull bytes off a duplex as they arrive.

/** The queued bytes at which makePull pauses its socket. */
const PULL_PAUSE_BYTES = 4 << 20;

/** The queued bytes at which makePull resumes a socket it paused. */
const PULL_RESUME_BYTES = 1 << 20;

/**
 * Returns a promise-based pull over a socket's data/end/error, so the HTTP
 * parser can `await` the next bytes without buffering the whole stream. When
 * the reader falls behind, for example because the destination it writes to
 * is not reading, the queue grows to PULL_PAUSE_BYTES and the socket is
 * paused, so the sender is held back instead of filling memory. It resumes
 * once the reader has taken the queue down to PULL_RESUME_BYTES.
 */
function makePull(sock: NodeJS.ReadableStream): () => Promise<Buffer | null> {
  const queue: Buffer[] = [];
  let queued = 0;
  let paused = false;
  let waiting: ((b: Buffer | null) => void) | null = null;
  let ended = false;
  let errored: Error | null = null;
  sock.on('data', (d: Buffer) => {
    if (waiting) {
      const w = waiting;
      waiting = null;
      w(d);
      return;
    }
    queue.push(d);
    queued += d.length;
    if (!paused && queued >= PULL_PAUSE_BYTES) {
      paused = true;
      sock.pause();
    }
  });
  sock.on('end', () => {
    ended = true;
    if (waiting) {
      const w = waiting;
      waiting = null;
      w(null);
    }
  });
  // A socket destroyed without an end (by this engine, or a reset) ends the
  // stream too, so a reader waiting on it is not left waiting forever.
  sock.on('close', () => {
    ended = true;
    if (waiting) {
      const w = waiting;
      waiting = null;
      w(null);
    }
  });
  sock.on('error', (e: Error) => {
    errored = e;
    if (waiting) {
      const w = waiting;
      waiting = null;
      w(null);
    }
  });
  return () => new Promise<Buffer | null>((resolve) => {
    if (queue.length) {
      // queue is not empty, so shift returns a chunk.
      const d = queue.shift()!;
      queued -= d.length;
      if (paused && queued <= PULL_RESUME_BYTES) {
        paused = false;
        sock.resume();
      }
      return resolve(d);
    }
    if (ended || errored) {
      return resolve(null);
    }
    waiting = resolve;
  });
}

/**
 * Gives the HTTP parser readUntil / readSome / readExact over a pull, holding
 * only the current unconsumed bytes (bounded by one chunk plus a head).
 */
class BufReader {
  private done = false;

  constructor(
      private readonly pull: () => Promise<Buffer | null>,
      private buf: Buffer) {}

  private async more(): Promise<boolean> {
    if (this.done) {
      return false;
    }
    const d = await this.pull();
    if (d === null) {
      this.done = true;
      return false;
    }
    this.buf = this.buf.length ? Buffer.concat([this.buf, d]) : d;
    return true;
  }

  /**
   * Returns the bytes before delim and consumes delim. At the end of the
   * stream it returns what is left, or null when nothing is.
   */
  async readUntil(delim: string): Promise<Buffer | null> {
    for (;;) {
      const i = this.buf.indexOf(delim);
      if (i >= 0) {
        const out = this.buf.subarray(0, i);
        this.buf = this.buf.subarray(i + delim.length);
        return out;
      }
      if (!(await this.more())) {
        return this.buf.length ? this.take() : null;
      }
    }
  }

  /** Returns up to max bytes, empty only at the end of the stream. */
  async readSome(max: number): Promise<Buffer> {
    if (!this.buf.length && !(await this.more())) {
      return Buffer.alloc(0);
    }
    const n = Math.min(max, this.buf.length);
    const out = this.buf.subarray(0, n);
    this.buf = this.buf.subarray(n);
    return out;
  }

  /** Returns n bytes, or fewer when the stream ends first. */
  async readExact(n: number): Promise<Buffer> {
    while (this.buf.length < n) {
      if (!(await this.more())) {
        break;
      }
    }
    return this.readSome(n);
  }

  private take(): Buffer {
    const o = this.buf;
    this.buf = Buffer.alloc(0);
    return o;
  }
}

/** A header block split into its start line and its headers. */
interface HeadLines {
  start: string;
  /** Lowercased names. */
  headers: Record<string, string>;
}

/**
 * Splits a raw header block into the start line and a lowercased header map.
 * Duplicate headers keep the last value (rare on requests).
 */
function parseHeadLines(raw: Buffer): HeadLines {
  const lines = raw.toString('latin1').split('\r\n');
  const start = lines[0] ?? '';
  const headers: Record<string, string> = {};
  for (const l of lines.slice(1)) {
    const i = l.indexOf(':');
    if (i > 0) {
      headers[l.slice(0, i).trim().toLowerCase()] = l.slice(i + 1).trim();
    }
  }
  return {start, headers};
}

/**
 * Yields the request/response body as a stream, decoding the wire framing
 * (content-length or chunked) but NOT buffering the whole body.
 */
async function* bodyChunks(
    reader: BufReader, headers: Record<string, string>,
    method?: string): AsyncGenerator<Buffer> {
  if (method === 'GET' || method === 'HEAD') {
    return;
  }
  const te = (headers['transfer-encoding'] ?? '').toLowerCase();
  if (te.includes('chunked')) {
    for (;;) {
      const line = await reader.readUntil('\r\n');
      if (line === null) {
        return;
      }
      const size = parseInt(line.toString('latin1').trim().split(';')[0], 16);
      // A 0-size chunk (or garbage) ends the body.
      if (!Number.isFinite(size) || size <= 0) {
        await reader.readUntil('\r\n');
        return;
      }
      let rem = size;
      while (rem > 0) {
        const c = await reader.readSome(rem);
        if (!c.length) {
          return;
        }
        rem -= c.length;
        yield c;
      }
      await reader.readExact(2); // trailing CRLF
    }
  }
  const clen = Number(headers['content-length'] ?? 0);
  if (clen > 0) {
    let rem = clen;
    while (rem > 0) {
      const c = await reader.readSome(rem);
      if (!c.length) {
        return;
      }
      rem -= c.length;
      yield c;
    }
  }
  // No framing header and not chunked: no body (a request without
  // content-length is bodyless; a response body with neither is handled by
  // connection close on the upstream side, which node's http client surfaces
  // as stream end).
}

/** Turns a hook's chunk result into bytes, or null for "no change". */
function asBuf(v: ChunkResult): Buffer | null {
  if (v == null) {
    return null;
  }
  return Buffer.isBuffer(v) ? v : Buffer.from(String(v), 'latin1');
}

/** One content hop on one request, with its fresh scratch ctx. */
interface Traversal {
  hop: Hop;
  ctx: Json;
}

type ChunkVerb = 'onRequestChunk' | 'onResponseChunk';

/**
 * Folds a body chunk through a sequence of hooks (request order, or response
 * REVERSE order). Each hook returns replacement bytes or nothing (pass
 * through). An empty result drops the chunk.
 */
async function applyDataChunk(
    seq: Traversal[], verb: ChunkVerb, chunk: Buffer): Promise<Buffer> {
  let cur = chunk;
  for (const t of seq) {
    const fn = t.hop.handler?.[verb];
    if (!fn) {
      continue;
    }
    const r = asBuf(await callHook(fn.call(t.hop.handler, cur, t.ctx)));
    if (r !== null) {
      cur = r;
    }
  }
  return cur;
}

/**
 * Flushes every hook's end-of-body bytes (the null chunk). Returns the
 * concatenated trailing bytes to emit before closing the body.
 */
async function applyEOF(seq: Traversal[], verb: ChunkVerb): Promise<Buffer> {
  const extra: Buffer[] = [];
  for (const t of seq) {
    const fn = t.hop.handler?.[verb];
    if (!fn) {
      continue;
    }
    const r = asBuf(await callHook(fn.call(t.hop.handler, null, t.ctx)));
    if (r && r.length) {
      extra.push(r);
    }
  }
  return extra.length ? Buffer.concat(extra) : Buffer.alloc(0);
}

/** Wraps bytes as one HTTP/1.1 chunked-transfer chunk. */
function chunkEncode(b: Buffer): Buffer {
  return Buffer.concat([
    Buffer.from(`${b.length.toString(16)}\r\n`, 'latin1'),
    b,
    Buffer.from('\r\n', 'latin1'),
  ]);
}

/** An HTTP field name: one or more token characters (RFC 9110, 5.6.2). */
const FIELD_NAME = /^[!#$%&'*+.^_`|~0-9A-Za-z-]+$/;

/** An HTTP field value as latin1 can carry it: tab, space, VCHAR, obs-text. */
const FIELD_VALUE = /^[\t\x20-\x7e\x80-\xff]*$/;

/**
 * Returns one header line for a head the engine writes itself. Throws when
 * the name is not an HTTP token or the value holds anything but tab, visible
 * ASCII, space and the bytes 0x80-0xFF, so a hook cannot end the line early
 * and add headers of its own. The head is encoded as latin1, which keeps
 * only the low byte of a character, so a character above 0xFF is refused
 * too: U+010D would otherwise reach the wire as CR.
 */
function fieldLine(name: string, value: string): string {
  if (!FIELD_NAME.test(name)) {
    throw new Error(`header name ${JSON.stringify(name)} is not a token`);
  }
  if (!FIELD_VALUE.test(value)) {
    throw new Error(`header ${name} has a character not allowed in a value`);
  }
  return `${name}: ${value}\r\n`;
}

/**
 * Builds the status line and header block for the box, using chunked
 * transfer (the body length is unknown until hooks finish streaming). Each
 * header line is checked by fieldLine, so a hook name or value cannot split
 * the response and smuggle headers. Throws on an invalid header (the caller
 * fails closed with a 502).
 */
function serializeResponseHead(
    status: number, headers: Record<string, string | string[]>): Buffer {
  let out = `HTTP/1.1 ${status}\r\n`;
  for (const [k, v] of Object.entries(headers)) {
    const lk = k.toLowerCase();
    if (lk === 'content-length' || lk === 'transfer-encoding' ||
        lk === 'connection') {
      continue;
    }
    for (const one of Array.isArray(v) ? v : [v]) {
      out += fieldLine(k, one);
    }
  }
  out += 'Transfer-Encoding: chunked\r\nConnection: close\r\n\r\n';
  return Buffer.from(out, 'latin1');
}

// CONTENT tier: one HTTP/1.1 request over a decrypted (or plain) duplex.

/** Where serveHTTP sends a request, and the hops it passes through. */
interface ServeOptions {
  /** The content hops the request and its response pass through. */
  contentHops: Hop[];
  /**
   * Whether the request goes on to the origin. It is false for a terminal
   * chain (no `tls: originate`); then only a hook that responds can produce
   * an answer.
   */
  forwardToUpstream: boolean;
  host: string;
  port: number;
  scheme: 'http' | 'https';
  /** Opens the connection to the origin. */
  dial: Dial;
  /** How long a switched connection waits for its origin to take bytes. */
  stallMs: number;
}

/** A response a hook gave in place of the origin's. */
interface LocalResponse {
  status: number;
  headers: Record<string, string>;
  body: Buffer;
}

/** The origin's socket after it switched protocols. */
interface SwitchedSocket {
  socket: net.Socket;
  /** The bytes the origin sent after its 101 head. */
  head: Buffer;
}

/** How the origin answered: a response, and its socket if it switched. */
interface OriginAnswer {
  res: http.IncomingMessage;
  switched?: SwitchedSocket;
}

/**
 * Serves one HTTP/1.1 request. It reads the request head, runs onRequest in
 * order (a hook may respond/deny and break the chain), streams the request
 * body upstream through onRequestChunk, then streams the upstream response
 * back through onResponse/onResponseChunk in REVERSE.
 */
async function serveHTTP(
    client: net.Socket | tls.TLSSocket, initial: Buffer,
    options: ServeOptions): Promise<void> {
  const {contentHops, forwardToUpstream, host, port, scheme, dial, stallMs} =
      options;
  const reader = new BufReader(makePull(client), initial);
  const rawHead = await reader.readUntil('\r\n\r\n');
  if (rawHead === null) {
    client.destroy();
    return;
  }
  const {start, headers} = parseHeadLines(rawHead);
  const m = start.match(/^([A-Z]+)\s+(\S+)\s+HTTP\/1\.[01]$/i);
  if (!m) {
    client.end('HTTP/1.1 400 Bad Request\r\n\r\n');
    return;
  }
  const method = m[1].toUpperCase();
  // For a plain forward-proxy request the target is an absolute URL; for a
  // terminated TLS request it is an origin-form path.
  const path = scheme === 'http' && /^https?:\/\//i.test(m[2]) ?
      new URL(m[2]).pathname + new URL(m[2]).search :
      m[2];

  // Whether the box asked to switch protocols is read from its own head,
  // before any hook runs. A hook may still change the Upgrade header's value.
  const upgrade = isUpgrade(method, headers);

  const seq: Traversal[] = contentHops.map((hop) => ({hop, ctx: {}}));
  const reqHead: RequestHead = {host, port, method, path, headers};

  // onRequest in order. A respond/deny short-circuits; the hops the request
  // already passed (including the responder) unwind the response in reverse.
  let traversed = 0;
  let localResponse: LocalResponse | null = null;
  for (let i = 0; i < seq.length; i++) {
    traversed = i + 1;
    const t = seq[i];
    const fn = t.hop.handler?.onRequest;
    if (!fn) {
      continue;
    }
    let verdict: Json | void;
    try {
      verdict = await callHook(fn.call(t.hop.handler, reqHead, t.ctx));
    } catch (e) {
      client.end('HTTP/1.1 502 Bad Gateway\r\n\r\n');
      const msg = (e as Error)?.message ?? e;
      console.error(`warning: onRequest hook failed for ${host}: ${msg}`);
      return;
    }
    if (verdict?.action === 'respond' || verdict?.action === 'deny') {
      const dflt = verdict.action === 'deny' ? 403 : 200;
      localResponse = {
        status: Number(verdict.status ?? dflt),
        headers: (verdict.headers as Record<string, string>) ?? {},
        body: asBuf(verdict.body as ChunkResult) ?? Buffer.alloc(0),
      };
      break;
    }
    if (verdict?.headers) {
      Object.assign(reqHead.headers, verdict.headers as Record<string, string>);
    }
  }

  // The response unwinds in reverse.
  const respSeq = seq.slice(0, traversed).reverse();

  if (localResponse) {
    // Drain any request body the client is still sending, so the socket is
    // not left half-read (the box's client waits on us, not the other way
    // round). A local responder answers without upstream, so we discard it.
    await drain(bodyChunks(reader, reqHead.headers, method));
    await writeResponse(
        client, {status: localResponse.status, headers: localResponse.headers},
        singleChunk(localResponse.body), respSeq, host);
    return;
  }

  if (!forwardToUpstream) {
    await drain(bodyChunks(reader, reqHead.headers, method));
    const body = Buffer.from(
        'request reached the last hook but the chain is terminal — add a ' +
            'hook that responds, or a `tls: originate` to reach the upstream',
        'latin1');
    await writeResponse(
        client, {status: 502, headers: {}}, singleChunk(body), respSeq, host);
    return;
  }

  // Forward upstream, streaming the request body through onRequestChunk.
  const isDefaultPort = (scheme === 'https' && port === 443) ||
      (scheme === 'http' && port === 80);
  // An IPv6 literal goes back into brackets in the Host header.
  const hostLiteral = host.includes(':') ? `[${host}]` : host;
  const authority = isDefaultPort ? hostLiteral : `${hostLiteral}:${port}`;
  const outHeaders: Record<string, string> = {};
  for (const [k, v] of Object.entries(reqHead.headers)) {
    const lk = k.toLowerCase();
    if (lk === 'host' || lk === 'proxy-connection' || lk === 'content-length' ||
        lk === 'connection') {
      continue;
    }
    outHeaders[k] = v;
  }
  outHeaders['host'] = authority;
  // An upgrade keeps its Upgrade header (copied above) and asks the origin to
  // upgrade. Every other request closes after its response.
  outHeaders['connection'] = upgrade ? 'Upgrade' : 'close';

  // The connection is opened by dial, which checks the address; the HTTP
  // client gets that socket and never looks the name up itself. TLS to the
  // origin runs over it and checks the certificate against the name, so
  // through an upstream's CONNECT tunnel the origin is checked exactly as on
  // a direct dial. A socket from an upstream comes paused; TLS reads it by
  // itself, and the plain HTTP client does not resume a socket it is given,
  // so it is resumed here, in the same tick the client attaches its reader.
  let sock: net.Socket;
  try {
    sock = await dial(host, port, scheme === 'https' ? 'connect' : 'http');
  } catch (e) {
    await drain(bodyChunks(reader, reqHead.headers, method));
    client.end(egressResponse(e));
    return;
  }
  const mod = scheme === 'https' ? https : http;
  const createConnection = () => scheme === 'https' ?
      tls.connect({
        socket: sock,
        host,
        servername: net.isIP(host) ? undefined : host,
        rejectUnauthorized: true,
      }) :
      sock.resume();
  const requestOptions: http.RequestOptions =
      {host, port, method, path, headers: outHeaders, createConnection};
  const upReq = mod.request(requestOptions);

  // node reports a 101 as "upgrade", not "response", and hands over the
  // socket with any bytes the origin sent after the head. The listener is
  // added only for an upgrade request, so a 101 the box did not ask for has
  // no listener and node closes the connection (a 502 below).
  const answerPromise = new Promise<OriginAnswer>((resolve, reject) => {
    upReq.on('response', (res) => {
      resolve({res});
    });
    if (upgrade) {
      upReq.on('upgrade', (res, socket, head) => {
        resolve({res, switched: {socket, head}});
      });
    }
    upReq.on('error', reject);
  });

  // Pump the request body up, one transformed chunk at a time. An upgrade's
  // body (a WebSocket handshake has none) passes untouched: whatever a hook
  // returned for it, even for the end of the body, would reach the origin
  // ahead of the box's first frame.
  try {
    for await (const chunk of bodyChunks(reader, reqHead.headers, method)) {
      const out =
          upgrade ? chunk : await applyDataChunk(seq, 'onRequestChunk', chunk);
      if (out.length) {
        upReq.write(out);
      }
    }
    const tail =
        upgrade ? Buffer.alloc(0) : await applyEOF(seq, 'onRequestChunk');
    if (tail.length) {
      upReq.write(tail);
    }
    upReq.end();
  } catch (e) {
    upReq.destroy();
    client.end('HTTP/1.1 502 Bad Gateway\r\n\r\n');
    const msg = (e as Error)?.message ?? String(e);
    logEvent({t: 'stream-error', stage: 'request', host, path, msg});
    console.error(`warning: request stream failed for ${host}: ${msg}`);
    return;
  }

  let answer: OriginAnswer;
  try {
    answer = await answerPromise;
  } catch (e) {
    client.end('HTTP/1.1 502 Bad Gateway\r\n\r\n');
    const msg = (e as Error)?.message ?? String(e);
    logEvent({t: 'stream-error', stage: 'upstream', host, path, msg});
    console.error(`warning: upstream error for ${host}: ${msg}`);
    return;
  }
  const upRes = answer.res;
  logEvent({t: 'upstream', host, path, status: upRes.statusCode ?? 0});

  const respHead: ResponseHead =
      {host, status: upRes.statusCode ?? 502, headers: {}};
  for (const [k, v] of Object.entries(upRes.headers)) {
    respHead.headers[k] = Array.isArray(v) ? v.join(', ') : String(v ?? '');
  }
  if (answer.switched) {
    await relayUpgrade({
      client,
      reader,
      upSock: answer.switched.socket,
      upHead: answer.switched.head,
      head: respHead,
      respSeq,
      host,
      path,
      rawHeaders: upRes.headers,
      stallMs,
    });
    return;
  }
  await writeResponse(client, respHead, upRes, respSeq, host, upRes.headers);
  if (upgrade) {
    // The request asked the origin to keep the connection (Connection:
    // Upgrade), and it answered without switching; nothing else uses it.
    upReq.destroy();
    sock.destroy();
  }
}

/**
 * Reports whether a request head asks to switch protocols: a GET with no
 * body, a Connection header with the token "upgrade" and an Upgrade header
 * naming the protocol. Any other request is sent as a normal request, so its
 * body passes through onRequestChunk even when it carries Upgrade headers.
 * Header names are lowercase here (parseHeadLines).
 */
function isUpgrade(method: string, headers: Record<string, string>): boolean {
  if (method !== 'GET' || headers['transfer-encoding'] !== undefined) {
    return false;
  }
  const length = headers['content-length'];
  if (length !== undefined && length.trim() !== '0') {
    return false;
  }
  const tokens = (headers['connection'] ?? '')
                     .toLowerCase()
                     .split(',')
                     .map((t) => t.trim());
  return tokens.includes('upgrade') && (headers['upgrade'] ?? '').trim() !== '';
}

/**
 * Returns the head the box gets with set-cookie as separate lines, from the
 * origin's array, but only while the hooks left the joined value as it was.
 * A hook that removed or rewrote set-cookie keeps what it wrote.
 */
function withSetCookieLines(
    headers: Record<string, string>,
    raw: http.IncomingHttpHeaders | undefined):
    Record<string, string | string[]> {
  const out: Record<string, string | string[]> = {...headers};
  const lines = raw?.['set-cookie'];
  if (Array.isArray(lines) && out['set-cookie'] === lines.join(', ')) {
    out['set-cookie'] = lines;
  }
  return out;
}

/** What relayUpgrade needs once the origin has switched protocols. */
interface UpgradeRelay {
  client: net.Socket | tls.TLSSocket;
  /** The box's reader, which may already hold bytes sent after the head. */
  reader: BufReader;
  /** The origin's switched socket. */
  upSock: net.Socket;
  /** The bytes the origin sent after its 101 head. */
  upHead: Buffer;
  /** The origin's 101 head, before onResponse runs. */
  head: ResponseHead;
  respSeq: Traversal[];
  host: string;
  path: string;
  /** The origin's headers as node parsed them, for a multi-valued one. */
  rawHeaders: http.IncomingHttpHeaders;
  stallMs: number;
}

/** The state both copy directions of a switched connection share. */
interface Switched {
  client: net.Socket | tls.TLSSocket;
  upSock: net.Socket;
  /** Bytes copied from the box to the origin. */
  bytesUp: number;
  /** Bytes copied from the origin to the box. */
  bytesDown: number;
  /** Who closed the connection, or '' while it is open. */
  closedBy: string;
  /** Closes both sides once, and records who closed them. */
  close: (by: string) => void;
}

/**
 * Answers the box after the origin switched protocols. It runs onResponse
 * (reverse) over the 101 head and writes it to the box. Then it copies bytes
 * both ways untouched until either side closes, and closing one side closes
 * the other. No chunk hook runs on these bytes. If a hook changes the status
 * away from 101, the box gets that status with no body and the origin's
 * connection is closed.
 */
async function relayUpgrade(relay: UpgradeRelay): Promise<void> {
  const {client, reader, upSock, upHead, host, path, stallMs} = relay;
  const resHead = await runOnResponse(relay.respSeq, relay.head, host);
  const status = Number(resHead.status);
  if (status !== 101) {
    upSock.destroy();
    await writeResponse(
        client, {status, headers: resHead.headers},
        singleChunk(Buffer.alloc(0)), [], host);
    return;
  }
  const outHeaders = withSetCookieLines(resHead.headers, relay.rawHeaders);
  let switchHead: Buffer;
  try {
    switchHead = serializeSwitchHead(outHeaders);
  } catch {
    upSock.destroy();
    client.end('HTTP/1.1 502 Bad Gateway\r\n\r\n');
    return;
  }
  client.write(switchHead);
  const protocol = resHead.headers['upgrade'] ?? '';
  logEvent({t: 'upgrade', host, path, protocol});

  // When one side closes, the other is ended, so the bytes already written
  // to it are flushed, and then destroyed, so a peer that keeps its half
  // open is not left holding the connection.
  const conn: Switched = {
    client,
    upSock,
    bytesUp: 0,
    bytesDown: 0,
    closedBy: '',
    close: (by: string) => {
      if (conn.closedBy) {
        return;
      }
      conn.closedBy = by;
      logEvent({
        t: 'upgrade-close',
        host,
        path,
        closedBy: by,
        bytesUp: conn.bytesUp,
        bytesDown: conn.bytesDown,
      });
      endThenDestroy(client);
      endThenDestroy(upSock);
    },
  };
  upSock.on('error', () => {
    conn.close('origin');
  });
  upSock.on('close', () => {
    conn.close('origin');
  });
  copyOriginToBox(conn, upHead);
  await copyBoxToOrigin(conn, reader, stallMs);
}

/**
 * Builds the 101 head for the box. Like serializeResponseHead it checks each
 * header line with fieldLine, but it keeps Connection and Upgrade and adds no
 * framing, because no HTTP body follows a 101.
 */
function serializeSwitchHead(
    headers: Record<string, string | string[]>): Buffer {
  let out = 'HTTP/1.1 101 Switching Protocols\r\n';
  for (const [k, v] of Object.entries(headers)) {
    for (const one of Array.isArray(v) ? v : [v]) {
      out += fieldLine(k, one);
    }
  }
  return Buffer.from(out + '\r\n', 'latin1');
}

/**
 * Copies origin to box. The bytes the origin sent with its 101 go first. The
 * origin is paused while the box is not taking bytes.
 */
function copyOriginToBox(conn: Switched, upHead: Buffer): void {
  const {client, upSock} = conn;
  if (upHead.length) {
    conn.bytesDown += upHead.length;
    client.write(upHead);
  }
  upSock.on('data', (d: Buffer) => {
    conn.bytesDown += d.length;
    if (!client.write(d)) {
      upSock.pause();
    }
  });
  client.on('drain', () => {
    upSock.resume();
  });
  upSock.resume();
}

/**
 * Copies box to origin, through the reader, which may already hold bytes the
 * box sent right after its handshake. The reader ends when the box's stream
 * ends, closes or fails, and that closes the origin's side. While the origin
 * is not reading, the reader stops taking bytes, so its queue fills and the
 * box's socket is paused (makePull). If the box's socket closes or fails
 * meanwhile, the relay stops waiting for the origin: it hands the origin what
 * the reader still holds and closes, and endThenDestroy bounds how long those
 * bytes may take to flush. A box that closes after the pause is seen once the
 * origin reads again, because its close is behind the bytes it sent before
 * it. So a wait for the origin that lasts stallMs closes both sides, logged
 * as closed by "stall"; the byte counts include what the origin had not yet
 * taken.
 */
async function copyBoxToOrigin(
    conn: Switched, reader: BufReader, stallMs: number): Promise<void> {
  const {client, upSock} = conn;
  let boxGone = client.destroyed;
  const onBoxGone = () => {
    boxGone = true;
  };
  client.on('close', onBoxGone);
  client.on('error', onBoxGone);
  try {
    for (;;) {
      const chunk = await reader.readSome(65536);
      if (!chunk.length) {
        break;
      }
      conn.bytesUp += chunk.length;
      if (!upSock.write(chunk) && !boxGone) {
        const how = await originDrainedOrBoxGone(upSock, client, stallMs);
        if (how === 'stall') {
          conn.close('stall');
        }
      }
      if (conn.closedBy) {
        return;
      }
    }
    conn.close('box');
  } finally {
    client.removeListener('close', onBoxGone);
    client.removeListener('error', onBoxGone);
  }
}

/**
 * Waits until the origin's socket drains or closes, or the box's socket
 * closes or fails, and answers "ok". After stallMs with none of these it
 * answers "stall". It removes the listeners that did not fire and the timer,
 * so a long connection does not collect one per blocked write.
 */
function originDrainedOrBoxGone(
    upSock: net.Socket, client: net.Socket | tls.TLSSocket,
    stallMs: number): Promise<'ok' | 'stall'> {
  return new Promise<'ok' | 'stall'>((resolve) => {
    const finish = (how: 'ok' | 'stall') => {
      clearTimeout(timer);
      upSock.removeListener('drain', done);
      upSock.removeListener('close', done);
      client.removeListener('close', done);
      client.removeListener('error', done);
      resolve(how);
    };
    const done = () => {
      finish('ok');
    };
    const timer = setTimeout(() => {
      finish('stall');
    }, stallMs);
    upSock.on('drain', done);
    upSock.on('close', done);
    client.on('close', done);
    client.on('error', done);
  });
}

/**
 * How long endThenDestroy waits for a peer to read the bytes written before
 * the end.
 */
const UPGRADE_FLUSH_MS = 5_000;

/**
 * Ends a socket and destroys it once its writes are flushed, or after
 * UPGRADE_FLUSH_MS when the peer does not read them.
 */
function endThenDestroy(s: net.Socket | tls.TLSSocket): void {
  if (s.destroyed) {
    return;
  }
  setTimeout(() => {
    s.destroy();
  }, UPGRADE_FLUSH_MS).unref();
  if (s.writableFinished) {
    s.destroy();
    return;
  }
  s.once('finish', () => {
    s.destroy();
  });
  if (!s.writableEnded) {
    s.end();
  }
}

/**
 * Runs onResponse (reverse) over a response head and returns the head the box
 * should get. A hook that throws is skipped.
 */
async function runOnResponse(
    respSeq: Traversal[],
    head: {status: number; headers: Record<string, string>},
    host: string): Promise<ResponseHead> {
  const resHead: ResponseHead =
      {host, status: head.status, headers: {...head.headers}};
  for (const t of respSeq) {
    const fn = t.hop.handler?.onResponse;
    if (!fn) {
      continue;
    }
    try {
      const r = await callHook(fn.call(t.hop.handler, resHead, t.ctx));
      if (r?.status != null) {
        resHead.status = Number(r.status);
      }
      if (r?.headers) {
        Object.assign(resHead.headers, r.headers as Record<string, string>);
      }
    } catch (e) {
      const msg = (e as Error)?.message ?? e;
      console.error(`warning: onResponse hook failed for ${host}: ${msg}`);
    }
  }
  return resHead;
}

/** Adapts one Buffer into a body stream (for a local respond). */
async function* singleChunk(b: Buffer): AsyncGenerator<Buffer> {
  if (b.length) {
    yield b;
  }
}

/** Reads gen to its end and discards what it yields. */
async function drain(gen: AsyncGenerator<Buffer>): Promise<void> {
  try {
    for await (const _chunk of gen) {
      // Discard.
    }
  } catch {
    // Nobody reads this body, so a failure in it is dropped with it.
  }
}

/**
 * Runs onResponse (reverse) over the head, writes the head to the box with
 * chunked framing, then streams the body through onResponseChunk (reverse),
 * chunk-encoding each result and never buffering the body.
 */
async function writeResponse(
    client: net.Socket | tls.TLSSocket,
    head: {status: number; headers: Record<string, string>},
    body: AsyncIterable<Buffer>, respSeq: Traversal[], host: string,
    rawHeaders?: http.IncomingHttpHeaders): Promise<void> {
  const resHead = await runOnResponse(respSeq, head, host);
  // set-cookie may be multi-valued: pull the raw array through so each cookie
  // is emitted as its own header line.
  const outHeaders = withSetCookieLines(resHead.headers, rawHeaders);
  let status = Number(resHead.status);
  if (!Number.isInteger(status) || status < 200 || status > 599) {
    status = 502;
  }
  try {
    client.write(serializeResponseHead(status, outHeaders));
  } catch {
    client.end('HTTP/1.1 502 Bad Gateway\r\n\r\n');
    return;
  }
  try {
    for await (const chunk of body) {
      const buf = Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk);
      const out = await applyDataChunk(respSeq, 'onResponseChunk', buf);
      if (out.length) {
        client.write(chunkEncode(out));
      }
    }
    const tail = await applyEOF(respSeq, 'onResponseChunk');
    if (tail.length) {
      client.write(chunkEncode(tail));
    }
    client.write(Buffer.from('0\r\n\r\n', 'latin1'));
    client.end();
  } catch (e) {
    const msg = (e as Error)?.message ?? String(e);
    logEvent({t: 'stream-error', stage: 'response', host, msg});
    console.error(`warning: response stream failed for ${host}: ${msg}`);
    client.destroy();
  }
}

// Boot.

/**
 * Starts an engine listening on cfg.socket. It resolves once the engine is
 * listening; stop closes the listener.
 */
export async function start(cfg: EngineConfig): Promise<{stop: () => void}> {
  const hops = await resolveChain(cfg.chain);
  const {
    contentHops,
    connectHops,
    terminates,
    originates,
    terminateDomains,
    failOpen,
  } = classify(hops);
  const policyAllows = compilePolicy(cfg.allow ?? [], cfg.deny ?? []);
  // A malformed upstream stops the boot: an engine that fell back to dialing
  // the network would reach out by a route its host meant to close.
  const upstream =
      parseUpstream(cfg.upstream ?? process.env.DABS_UPSTREAM_PROXY);
  if (upstream) {
    for (const k of PROXY_ENV) {
      delete process.env[k];
    }
  }

  // shouldInspect decides whether THIS host's TLS is terminated and its
  // content inspected. With no `domains` list a terminate window covers every
  // host; a list scopes it with the SAME pattern grammar as the gate
  // (matchHost), so `*.example.com`, a bare apex, or an exact host all mean
  // here what they mean there. Traffic we don't care about passes through
  // un-decrypted.
  function shouldInspect(host: string): boolean {
    if (!terminates) {
      return false;
    }
    if (!terminateDomains) {
      return true;
    }
    return terminateDomains.some((d) => matchHost(d, host));
  }

  // Connection ledger: when DABS_CONNECT_LOG is set (inherited from the host
  // dabs process, as in
  // `DABS_CONNECT_LOG=~/.dabs/broker/connect.jsonl dabs recipe …`), append
  // one JSON line per dialed destination with its disposition. This is the ONLY
  // record of a connection the content hooks never see (a raw tunnel, an ECH
  // drop, or a policy DENY), so it is how you prove you caught every edge
  // (and whether a box's traffic is proxied at all, or being denied).
  const home = (process.env.HOME ?? '') + '/';
  const connLogPath = process.env.DABS_CONNECT_LOG ?
      process.env.DABS_CONNECT_LOG.replace(/^~\//, home) :
      '';
  logEvent = (o: object) => {
    if (!connLogPath) {
      return;
    }
    try {
      appendFileSync(connLogPath, JSON.stringify(o) + '\n');
    } catch {
      // The ledger is best effort; a failed write does not fail the request.
    }
  };
  function connLog(
      host: string, port: number, verdict: string, proto = 'connect',
      extra?: Json): void {
    logEvent({t: 'connect', proto, host, port, verdict, ...(extra ?? {})});
  }

  // gateConnection is the whole gate for one dialed destination, both proxy
  // paths: the engine-native static policy, then the module verdict. A
  // refusal is recorded in the ledger and nowhere else, the same treatment a
  // static deny gets, and the ledger keeps the two apart ("deny" is the
  // recipe's own allow/deny, "deny-module" a hook's onConnect, with the hop
  // and its reason). The address check comes later, in dial, when a
  // connection is opened.
  async function gateConnection(
      host: string, port: number, proto: string): Promise<boolean> {
    if (!policyAllows(host)) {
      connLog(host, port, 'deny', proto);
      return false;
    }
    const decision = await askConnectHops(connectHops, host, port);
    if (decision.allowed) {
      return true;
    }
    connLog(
        host, port, 'deny-module', proto,
        {hop: decision.hop, reason: decision.reason});
    return false;
  }

  // The operator's opt-in to local addresses; a malformed one stops the boot.
  const allowLocal =
      parseAllowLocal(cfg.allowLocal ?? process.env.DABS_EGRESS_ALLOW_LOCAL);
  if (allowLocal.length) {
    const list =
        allowLocal.map((p) => `${formatIP(p.ip)}/${p.bits}`).join(', ');
    console.warn(
        'warning: egress may reach these local or private addresses: ' + list);
  }
  const resolve = cfg.resolve ?? systemResolve;
  const networks = cfg.networks ?? hostNetworks;
  const connectAddress = cfg.connect ?? systemConnect;
  const connectTimeoutMs = cfg.connectTimeoutMs ?? CONNECT_ATTEMPT_MS;
  const helloTimeoutMs = cfg.helloTimeoutMs ?? HELLO_WAIT_MS;
  const upgradeStallMs = cfg.upgradeStallMs ?? UPGRADE_STALL_MS;

  // checkTarget checks host and returns what to connect to: in direct mode
  // every address the name resolves to, through an upstream the one host
  // upstreamTarget returns. connectTarget connects to what checkTarget
  // returned; dial is the two in a row, and opens every connection the
  // engine makes for a box. A refusal or a failure is recorded in the ledger
  // and thrown as an EgressRefused, an EgressFailed or an UpstreamAnswered
  // for the caller to answer the box with (egressResponse).
  function failed(
      e: unknown, host: string, port: number, proto: string): Error {
    const known = e instanceof EgressRefused || e instanceof EgressFailed ||
        e instanceof UpstreamAnswered;
    const r = known ? e : new EgressFailed((e as Error)?.message ?? String(e));
    let verdict: string;
    if (r instanceof EgressRefused) {
      verdict = 'deny-address';
    } else if (upstream) {
      verdict = 'upstream-refused';
    } else {
      verdict = 'unreachable';
    }
    const address =
        r instanceof EgressRefused && r.address ? {address: r.address} : {};
    connLog(
        host, port, verdict, proto,
        {...address, reason: clampReason(r.message)});
    return r;
  }
  async function checkTarget(
      host: string, port: number, proto: string): Promise<string[]> {
    try {
      if (upstream) {
        return [upstreamTarget(host, allowLocal, networks())];
      }
      return await resolveChecked(host, allowLocal, resolve, networks);
    } catch (e) {
      throw failed(e, host, port, proto);
    }
  }
  async function connectTarget(
      addrs: string[], host: string, port: number,
      proto: string): Promise<net.Socket> {
    try {
      if (upstream) {
        return await dialUpstream(upstream, addrs[0], port);
      }
      return await connectTo(
          addrs, port, host, connectAddress, connectTimeoutMs);
    } catch (e) {
      throw failed(e, host, port, proto);
    }
  }
  const dial: Dial = async (host, port, proto) =>
      connectTarget(await checkTarget(host, port, proto), host, port, proto);

  // A ledger line that says a connection was opened is written after it
  // opened, and names where it went: the address in direct mode, the
  // upstream through one. A refused or failed dial writes only its own line
  // (see failed). dialedTo is those fields for an open socket; dialAs is a
  // dial that writes verdict when it succeeds.
  function dialedTo(sock: net.Socket): Json {
    return upstream ?
        {upstream: authorityOf(upstream.host, upstream.port)} :
        {address: sock.remoteAddress};
  }
  function dialAs(verdict: string): Dial {
    return async (host, port, proto) => {
      const sock = await dial(host, port, proto);
      connLog(host, port, verdict, proto, dialedTo(sock));
      return sock;
    };
  }

  // Always mint the CA: dabs mounts ca.crt into every proxy box (the mount
  // origin must exist), and a chain that gains a `tls: terminate` later needs
  // it anyway.
  ensureCA(cfg.caDir);

  // Clients that rejected our leaf (pinning).
  const pinnedHosts = new Set<string>();

  // fail_open (from the `tls: terminate` hop): a host we CANNOT intercept (it
  // pins its cert) or cannot stand a terminator up for is TUNNELED raw and
  // recorded, instead of refused. For an OBSERVE-only proxy, which must keep
  // the box alive and note what it could not see; never for a
  // credential-injecting one, where failing closed is the guarantee. Off by
  // default (fail closed).

  // A TLS terminator per host:port: a node:tls server bound to a unix socket,
  // presenting the host's leaf. The CONNECT handler pipes the client's raw
  // TLS bytes into it; the server hands back a DECRYPTED duplex
  // (onDecrypted), which is either served as HTTP/1.1 or re-originated
  // untouched for any other protocol. Single-flighted like leafFor so
  // concurrent first contacts share one server. node:tls (not Bun's HTTP
  // server) is what lets a non-HTTP stream pass through: terminating a domain
  // never costs the box its other protocols.
  const terminators = new Map<string, Promise<string>>();
  function terminatorFor(host: string, port: number): Promise<string> {
    const key = `${host}:${port}`;
    const existing = terminators.get(key);
    if (existing) {
      return existing;
    }
    const p = makeTerminator(host, port);
    p.catch(() => {
      terminators.delete(key);
    });
    terminators.set(key, p);
    return p;
  }
  async function makeTerminator(host: string, port: number): Promise<string> {
    const leaf = await leafFor(cfg.caDir, host);
    // A unix socket path caps at ~104 bytes (macOS) and the temp caDir is
    // already long, so the NAME must stay short: a descriptive
    // `term-api.anthropic.com_443` overflows it and the listen fails. A short
    // hash of host:port is unique enough.
    const name = Bun.hash(`${host}:${port}`).toString(36).slice(0, 12);
    const sock = `${cfg.caDir}/t${name}.sock`;
    if (existsSync(sock)) {
      try {
        unlinkSync(sock);
      } catch {
        // A socket that cannot be removed fails the listen below.
      }
    }
    const srv = tls.createServer(
        {cert: leaf.cert, key: leaf.key, ALPNProtocols: ['http/1.1']},
        (tlsSock) => {
          onDecrypted(tlsSock, host, port).catch((e: unknown) => {
            const msg = (e as Error)?.message ?? e;
            console.error(`warning: proxy content error for ${host}: ${msg}`);
            tlsSock.destroy();
          });
        });
    // A client that PINS its cert rejects our leaf, and the handshake fails
    // here.
    srv.on('tlsClientError', () => {
      if (failOpen) {
        // The next connection to this host tunnels raw.
        pinnedHosts.add(host);
      } else {
        console.warn(`warning: refused ${host}: cannot intercept (client ` +
            'pins its cert) and inspection is required — failing closed');
      }
    });
    // Bind the per-host terminator socket. A listen failure must REJECT (not
    // throw an unhandled 'error' that takes the whole engine down) so the
    // CONNECT path can fall back: one host's terminator failing is not the
    // engine's death.
    await new Promise<void>((resolve, reject) => {
      srv.once('error', reject);
      srv.listen(sock, () => {
        srv.removeListener('error', reject);
        resolve();
      });
    });
    return sock;
  }

  // onDecrypted receives a decrypted client duplex. HTTP/1.1 goes to the
  // content path; the h2 preface or any other protocol re-originates a fresh
  // TLS to the real upstream and tunnels the decrypted bytes untouched.
  async function onDecrypted(
      tlsSock: tls.TLSSocket, host: string, port: number): Promise<void> {
    const first = await firstChunk(tlsSock);
    if (!Buffer.isBuffer(first)) {
      tlsSock.destroy();
      return;
    }
    const alpn = tlsSock.alpnProtocol;
    const isHTTP1 =
        (alpn === 'http/1.1' || alpn === false) && looksLikeHTTP1(first);
    if (isHTTP1) {
      await serveHTTP(tlsSock, first, {
        contentHops,
        forwardToUpstream: originates,
        host,
        port,
        scheme: 'https',
        dial: dialAs('originate'),
        stallMs: upgradeStallMs,
      });
      return;
    }
    // The box's stream is already past its TLS handshake, so a refusal can
    // only close it; dial has recorded why in the ledger.
    let raw: net.Socket;
    try {
      raw = await dialAs('originate')(host, port, 'connect');
    } catch {
      tlsSock.destroy();
      return;
    }
    const up = tls.connect(
        {
          socket: raw,
          host,
          servername: net.isIP(host) ? undefined : host,
          rejectUnauthorized: true,
        },
        () => {
          up.write(first);
          up.pipe(tlsSock);
          tlsSock.pipe(up);
        });
    const done = () => {
      tlsSock.destroy();
      up.destroy();
    };
    tlsSock.on('close', done);
    up.on('close', done);
    up.on('error', done);
  }

  // tunnel carries an allowed connection's raw bytes to an open upstream
  // socket, replaying the first chunk the box sent.
  function tunnel(client: net.Socket, up: net.Socket, first: Buffer) {
    if (client.destroyed) {
      up.destroy();
      return;
    }
    up.on('error', () => {
      client.destroy();
    });
    client.on('close', () => {
      up.destroy();
    });
    up.write(first);
    client.pipe(up);
    up.pipe(client);
  }

  // answer ends a client the engine will not serve. The client is resumed so
  // whatever it still sends is read and dropped, and the close completes.
  function answer(client: net.Socket, response: string | Buffer) {
    client.resume();
    client.end(response);
  }

  // handleConnect serves a CONNECT to host:port. The client is paused on
  // entry.
  async function handleConnect(
      client: net.Socket, host: string, port: number): Promise<void> {
    // POLICY then CONNECTION: the engine-native CONNECT gate, on the
    // plaintext host, before any tunnel, for every protocol, and then the
    // module hops outside a tls window. A refused host never gets a tunnel.
    if (!(await gateConnection(host, port, 'connect'))) {
      answer(client, 'HTTP/1.1 403 Forbidden\r\n\r\n');
      return;
    }

    // A connection that will be tunneled is opened before the 200, so a
    // refused address, a failed connection or an upstream's refusal is
    // answered with a status the box can read. An inspected one is opened
    // later, when the engine dials it for a request.
    const passthrough = failOpen && pinnedHosts.has(host);
    const inspect = shouldInspect(host) && !passthrough;
    // The address is read right after the dial, because a destroyed socket
    // no longer has one and every ledger line below names it.
    let up: net.Socket | null = null;
    let to: Json = {};
    if (!inspect) {
      try {
        up = await dial(host, port, 'connect');
      } catch (e) {
        answer(client, egressResponse(e));
        return;
      }
      to = dialedTo(up);
    }
    // The box may close during the dial. Nothing on the box's side will close
    // the open connection then, so it is closed here.
    const noHello = (reason: string) => {
      connLog(host, port, 'no-hello', 'connect', {...to, reason});
      client.destroy();
      up?.destroy();
    };
    if (client.destroyed) {
      noHello('the box closed before the connection opened');
      return;
    }
    client.resume();
    client.write('HTTP/1.1 200 Connection Established\r\n\r\n');

    const hello = await firstChunk(client, helloTimeoutMs);
    if (hello === 'closed') {
      noHello('the box closed before sending anything');
      return;
    }
    if (hello === 'timeout') {
      noHello(`the box sent nothing within ${helloTimeoutMs} ms`);
      return;
    }
    // ECH hides the SNI.
    if (!ALLOW_ECH && helloHasECH(hello)) {
      connLog(host, port, 'ech-drop', 'connect', to);
      client.destroy();
      up?.destroy();
      return;
    }

    if (inspect) {
      await inspectConnection(client, host, port, hello);
      return;
    }
    // No terminate window (or a learned-pinned host): raw-tunnel the allowed
    // connection straight to the real host. A pinning client is not broken,
    // and any protocol reaches an allowed domain.
    const verdict = passthrough ? 'tunnel-pinned' : 'tunnel';
    connLog(host, port, verdict, 'connect', to);
    // up is set: it is dialed whenever inspect is false.
    tunnel(client, up!, hello);
  }

  // inspectConnection pipes a CONNECT's client into the host's terminator,
  // replaying hello, the ClientHello the box already sent.
  async function inspectConnection(
      client: net.Socket, host: string, port: number,
      hello: Buffer): Promise<void> {
    let termSock: string;
    try {
      termSock = await terminatorFor(host, port);
    } catch (e) {
      // The terminator could not be stood up (e.g. a socket bind failure).
      // Best-effort tunnels raw and records it; strict inspection refuses
      // cleanly. Either way the engine stays up.
      if (failOpen) {
        client.pause();
        let raw: net.Socket;
        try {
          raw = await dialAs('tunnel-noterminator')(host, port, 'connect');
        } catch {
          client.destroy();
          return;
        }
        client.resume();
        tunnel(client, raw, hello);
        return;
      }
      connLog(host, port, 'refused-noterminator');
      const msg = (e as Error)?.message ?? e;
      console.warn(`warning: refused ${host}: no terminator (${msg}) and ` +
          'inspection is required — failing closed');
      client.destroy();
      return;
    }
    // "inspect" records the termination, which opens no connection. A
    // connection the engine then opens for what the box sends gets its own
    // "originate" line.
    connLog(host, port, 'inspect');
    // The terminator decrypts and calls onDecrypted.
    const inner = net.connect(termSock, () => {
      inner.write(hello);
      client.pipe(inner);
      inner.pipe(client);
    });
    const done = () => {
      client.destroy();
      inner.destroy();
    };
    client.on('close', done);
    inner.on('close', done);
    inner.on('error', done);
  }

  // handleForward serves a plain forward-proxy request
  // (`GET http://host/path`), which is already plaintext: it gates the host,
  // then serves the request through the content hops.
  async function handleForward(
      client: net.Socket, buf: Buffer, target: string): Promise<void> {
    const url = new URL(target);
    const host = canonicalHost(url.hostname);
    const port = Number(url.port || 80);
    if (!(await gateConnection(host, port, 'http'))) {
      answer(client, 'HTTP/1.1 403 Forbidden\r\n\r\n');
      return;
    }
    // An inspected request is recorded when the hooks get it, since a hook
    // may answer it without a connection; the connection, if any, gets an
    // "originate" line. A forwarded one is recorded once its connection
    // opens.
    const inspect = shouldInspect(host);
    if (inspect) {
      connLog(host, port, 'inspect', 'http');
    }
    const hooks = inspect ? contentHops : [];
    client.resume();
    await serveHTTP(client, buf, {
      contentHops: hooks,
      forwardToUpstream: hooks.length ? originates : true,
      host,
      port,
      scheme: 'http',
      dial: dialAs(inspect ? 'originate' : 'forward'),
      stallMs: upgradeStallMs,
    });
  }

  if (existsSync(cfg.socket)) {
    try {
      unlinkSync(cfg.socket);
    } catch {
      // A socket that cannot be removed fails the listen below.
    }
  }
  const server = net.createServer((client) => {
    client.on('error', () => {});
    client.once('data', async (buf) => {
      // The client is PAUSED from here until the next stage attaches its
      // reader. Between this listener firing and that reader, the socket
      // would otherwise flow with nothing listening, across real awaits (an
      // async onConnect hook, a name lookup, a dial), and bytes emitted then
      // would be dropped. Pausing holds them in the socket's own buffer; each
      // resume lands in the same tick as the reader that takes them.
      client.pause();
      try {
        const line = buf.toString('latin1').split('\r\n')[0];
        // The authority is host:port, or [v6]:port for an IPv6 literal.
        const connect =
            line.match(/^CONNECT\s+(\[[^\]\s]+\]|[^\s:[\]]+):(\d+)(?:\s|$)/i);
        if (connect) {
          const host = canonicalHost(connect[1]);
          await handleConnect(client, host, Number(connect[2]));
          return;
        }
        const httpReq =
            line.match(/^([A-Z]+)\s+(http:\/\/\S+)\s+HTTP\/1\.[01]/i);
        if (httpReq) {
          await handleForward(client, buf, httpReq[2]);
          return;
        }
        connLog(line.split(/\s+/)[0] || '?', 0, 'unhandled');
        answer(client, 'HTTP/1.1 501 Not Implemented\r\n\r\n');
      } catch (e) {
        const msg = (e as Error)?.message ?? e;
        console.error(`warning: proxy connection error: ${msg}`);
        try {
          answer(client, 'HTTP/1.1 403 Forbidden\r\n\r\n');
        } catch {
          // The client is already gone; there is nobody left to answer.
        }
      }
    });
  });
  await new Promise<void>((resolve) => {
    server.listen(cfg.socket, resolve);
  });
  return {
    stop: () => {
      server.close();
    },
  };
}

/**
 * Reports whether the first decrypted bytes begin an HTTP/1.x request line (a
 * method token then an HTTP/1 version) and are NOT the HTTP/2 connection
 * preface, which also starts with an uppercase token.
 */
function looksLikeHTTP1(buf: Buffer): boolean {
  const head = buf.toString('latin1', 0, Math.min(buf.length, 8192));
  if (head.startsWith('PRI * HTTP/2')) {
    return false; // h2 preface
  }
  const line = head.split('\r\n')[0];
  return /^[A-Z]+\s+\S+\s+HTTP\/1\.[01]$/.test(line);
}

// CLI entry: `bun engine.ts <config.json>`.
if (import.meta.main) {
  const path = process.argv[2];
  if (!path) {
    console.error('usage: bun engine.ts <config.json>');
    process.exit(2);
  }
  // The file is the engine's config as engine.go writes it.
  const cfg = (await Bun.file(path).json()) as EngineConfig;
  await start(cfg);
  const upstream = process.env.DABS_UPSTREAM_PROXY;
  const allow = (cfg.allow ?? []).length;
  const deny = (cfg.deny ?? []).length;
  console.log(
      `proxy engine → ${cfg.socket} (${cfg.chain.length} hops, ` +
      `allow=${allow} deny=${deny}` +
      `${upstream ? `, upstream=${upstream}` : ''})`);
}
