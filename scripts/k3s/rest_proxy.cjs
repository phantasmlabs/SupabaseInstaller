'use strict'
const http = require('node:http')
const {performance} = require('node:perf_hooks')

// Terminate each HTTP hop independently. In particular, never forward a
// client-nominated connection extension or a framing field for decoded data.
const hop = new Set(['connection', 'keep-alive', 'proxy-connection', 'proxy-authenticate',
  'proxy-authorization', 'te', 'trailer', 'transfer-encoding', 'upgrade', 'expect'])
const protectedNames = new Map(['authorization', 'apikey', 'host', 'content-length', 'cookie',
  'content-profile', 'accept-profile', 'prefer', 'range', 'content-type'].map((name,i)=>[name,1<<i]))

// Both http.request and writeHead accept flat header lists. Avoid a second
// normalized multimap and the per-field setHeader calls on each hop.
function headers(message, request) {
  const out = []
  const raw = message.rawHeaders
  let extensions, bytes, seen=0
  for (let i=0; i<raw.length; i+=2) {
    const name = raw[i].toLowerCase()
    const value = raw[i+1]
    if (name === 'connection') {
      const tokens = value.toLowerCase()
      if (tokens !== 'keep-alive') {
        extensions ??= new Set()
        for (const token of tokens.split(',')) {
          const key = token.trim()
          if (request && protectedNames.has(key)) throw Error('ambiguous connection header')
          extensions.add(key)
        }
      }
      continue
    }
    if (request && name === 'upgrade') throw Error('unsupported upgrade')
    if (request && name === 'transfer-encoding') {
      if (value.toLowerCase() !== 'chunked') throw Error('invalid encoding')
      out.push(name,'chunked')
      bytes = -1
      continue
    }
    if (hop.has(name)) continue
    if (request) {
      const flag = protectedNames.get(name)
      if (seen & flag) throw Error('duplicate request header')
      seen |= flag
    }
    if (name === 'content-length') bytes = Number(value)
    out.push(name,value)
  }
  // Connection may appear after the field it nominates. Never remove
  // regenerated chunked framing from a decoded upload.
  if (extensions) {
    let n=0
    for (let i=0; i<out.length; i+=2) {
      const name=out[i]
      if (name !== 'transfer-encoding' && extensions.has(name)) {
        if (name === 'content-length') bytes=undefined
        continue
      }
      out[n++]=name
      out[n++]=out[i+1]
    }
    out.length=n
  }
  return {out,bytes,host:!!(seen & protectedNames.get('host'))}
}

function createProxy(dispatcher, {timeoutMs=60000, maxConnections=1024}={}) {
  if (typeof dispatcher?.acquire !== 'function' || !Number.isSafeInteger(timeoutMs) ||
      timeoutMs <= 0 || timeoutMs > 2147483647 || !Number.isSafeInteger(maxConnections) ||
      maxConnections <= 0) throw Error('invalid REST proxy settings')
  const server = http.createServer(async (req, res) => {
    const signal = new AbortController()
    let lease, upstream, response, timer, start, finished = false

    function finish(status) {
      if (finished) return
      finished = true
      clearTimeout(timer)
      if (lease) lease.release(status, performance.now() - start)
    }

    function fail(status) {
      if (finished) return
      signal.abort()
      if (upstream) {
        req.unpipe(upstream)
        upstream.destroy()
      }
      response?.destroy()
      finish(status === 499 ? 499 : 0)
      if (status === 499 || res.destroyed) return
      if (res.headersSent) {
        // A truncated stream is not a complete successful response.
        res.destroy()
        return
      }
      if (!req.complete) res.shouldKeepAlive = false
      req.resume()
      res.writeHead(status, {'content-type':'application/json', 'cache-control':'no-store'})
      res.end('{}')
    }

    const disconnected = () => fail(499)
    const transportError = () => fail(502)
    req.on('error', disconnected)
    req.on('aborted', disconnected)
    res.on('close', () => { if (!res.writableFinished) disconnected() })
    res.on('error', disconnected)
    if (!req.url.startsWith('/') || req.url.startsWith('//')) return fail(400)
    let forwarded
    try { forwarded = headers(req, true) } catch { return fail(400) }
    // Do not consume or buffer bodies while waiting for an admission slot.
    try { lease = await dispatcher.acquire(signal.signal) } catch { return fail(503) }
    if (!lease) return fail(503)
    if (finished) return lease.release(499, 0)
    start = performance.now()
    timer = setTimeout(() => fail(504), timeoutMs)
    try {
      // A lost response may follow a committed mutation. Issue exactly one
      // request, including on stale keep-alive sockets and upstream redirects.
      // Array-form requests do not synthesize Host for HTTP/1.0 clients.
      if (!forwarded.host) forwarded.out.push('host',lease.host + (lease.port===80?'':':'+lease.port))
      upstream = http.request({host:lease.host, port:lease.port, agent:lease.agent,
        method:req.method, path:req.url, headers:forwarded.out}, reply => {
        if (finished) return reply.destroy()
        response = reply
        reply.on('error', transportError)
        reply.on('aborted', transportError)
        try {
          const {out,bytes} = headers(reply,false)
          res.writeHead(reply.statusCode, out)
          // A bounded, known-length reply can finish in one write. Leave
          // chunked, streaming and large responses on the backpressured path.
          if (bytes>=0 && bytes<=4096) {
            let body, offset=0
            reply.on('data', chunk => {
              if (chunk.length===bytes) body=chunk
              else {
                body ??= Buffer.alloc(bytes)
                chunk.copy(body,offset)
                offset+=chunk.length
              }
            })
            reply.on('end', () => {
              if (!reply.complete) return fail(502)
              finish(reply.statusCode)
              if (!res.destroyed) res.end(body)
            })
          } else {
            reply.on('end', () => reply.complete ? finish(reply.statusCode) : fail(502))
            reply.pipe(res)
          }
        } catch { fail(502) }
      })
      upstream.on('error', transportError)
      // Only consume bytes already received in full after admission.
      if (req.complete && req.readableLength<=4096 &&
          (forwarded.bytes ?? 0)===req.readableLength) {
        upstream.end(req.read() ?? undefined)
        req.resume()
      } else req.pipe(upstream)
    } catch { fail(502) }
  })
  server.maxConnections = maxConnections
  return server
}

module.exports = {createProxy}
