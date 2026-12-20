'use strict'
const {Catalog}=require('./shop_catalog.cjs')
const test=require('node:test')
const assert=require('node:assert/strict')
test('same version coalesces, stale or invalidated reads fall back', async()=>{
  const rows=Array(20).fill({stock:10})
  const source={version:'v1',rows}
  const cache=new Catalog(async()=>({...source}))
  const hits=await Promise.all(Array.from({length:50},()=>cache.get(7,'v1')))
  assert.ok(hits.every(r=>r===rows))
  assert.equal(cache.stats.replica,1)
  assert.equal(cache.stats.joined,49)
  assert.equal(await cache.get(7,'v2'),null)
  assert.equal(cache.pages.size,0)
  source.version='v2'
  source.rows=Array(20).fill({stock:9})
  assert.equal((await cache.get(7,'v2'))[0].stock,9)
  assert.equal(await cache.get(7,'v1'),null)
})
test('a late old response cannot serve a new version',async()=>{
  const pending=[]
  const cache=new Catalog(()=>new Promise(resolve=>pending.push(resolve)))
  const one=cache.get(3,'one')
  const two=cache.get(3,'two')
  pending[1]({version:'two',rows:Array(20).fill(2)})
  assert.equal((await two)[0],2)
  pending[0]({version:'one',rows:Array(20).fill(1)})
  assert.equal((await one)[0],1)
  const newer=cache.get(3,'two')
  pending[2]?.(null)
  assert.notEqual((await newer)?.[0],1)
})
test('failed reads never populate cache',async()=>{
  const cache=new Catalog(async()=>{throw Error('unavailable')})
  assert.equal(await cache.get(0,'v1'),null)
  assert.equal(cache.pending.size,0)
  assert.equal(cache.pages.size,0)
})
