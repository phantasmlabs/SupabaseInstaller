import { APIError } from '@/api/client'
import type { Snapshot } from '../ha/ElasticPanel'
import { capabilities } from './Capabilities'

const starter = {phase:'protected',primary:'a',standby:'b',witness:'w',automatic:true,synchronous:true,available:false}
const nodes = ['a','b','w'].map((name,i)=>({name,ip:'10.0.0.'+(i+1),ready:true,role:i===2?'witness' as const:undefined}))
const now = Math.floor(Date.now()/1000)
const health = {at:now,quorum:'ready' as const,voters:3,controller:'recorded' as const,holder:'a',term:1,
  heartbeat:now,writer:'a',sync:1,expected:1}
const live = {starter,nodes,cluster:'demo',ssh:false,busy:false,health}
const mode = 'K'

it('projects six layouts without changing inventory or authorizing two-node failover',()=>{
  for (const m of ['S','H'] as const) expect(capabilities({mode:m})).toMatchObject({topology:m,automatic:false})
  const single = { ...live, nodes:nodes.slice(0,1), starter:{...starter,standby:undefined,witness:undefined,phase:'single'} }
  expect(capabilities({mode,live:single})).toMatchObject({topology:'K1',automatic:false})
  const pair = {...live,nodes:nodes.slice(0,2),starter:{...starter,witness:undefined}}
  expect(capabilities({mode,live:pair})).toMatchObject({topology:'K2',automatic:false})
  const before = JSON.stringify(live)
  const a = capabilities({mode,live})
  expect(a).toMatchObject({topology:'K3',automatic:true})
  expect(capabilities({mode,live})).toEqual(a)
  expect(JSON.stringify(live)).toBe(before)
  const snapshot = {database:{primary:'a',replicas:['b','c']},services:[{role:'rest',desired:2,ready:1}]} as Snapshot
  expect(capabilities({mode,snapshot})).toMatchObject({topology:'K3D',automatic:false,replicas:[{desired:2,ready:1}]})
  expect(capabilities({mode,snapshot,live})).toMatchObject({topology:'unknown',automatic:false})
})

it('never advertises protection from stale, absent or inaccessible evidence',()=>{
  for (const h of [undefined, {...health,heartbeat:undefined}, {...health,heartbeat:now-70}, {...health,holder:'w'},
    {...health,expected:0,sync:0}, {...health,voters:2}])
    expect(capabilities({mode, live:{...live,health:h}}).automatic).toBe(false)
  expect(capabilities({mode})).toMatchObject({topology:'unknown',automatic:false})
  for (const [error,reason] of [[new APIError(403,'',''),'Permission denied'],[new APIError(404,'',''),'Not installed'],
    [new Error(),'Unreachable']] as const)
    expect(capabilities({mode,live,error})).toMatchObject({automatic:false,reason})
  expect(capabilities({mode,live,disabled:true})).toMatchObject({automatic:false,reason:'Disabled'})
  expect(capabilities({mode,live,stale:true})).toMatchObject({automatic:false,reason:'Stale'})
  expect(capabilities({mode,live:{...live,nodes:nodes.slice(0,2)}}).automatic).toBe(false)
})

it('keeps missing desired counts unknown and rejects partial observations',()=>{
  const observed = {...live,nodes:nodes.map(n=>({...n,workloads:[{role:'rest',ready:1,running:1}]}))}
  expect(capabilities({mode,live:observed}).replicas).toEqual([{name:'rest',ready:3}])
  expect(capabilities({mode,live:{...observed,nodes:[nodes[0],...observed.nodes.slice(1)]}}).replicas).toEqual([])
  expect(capabilities({mode,live:{...live,starter:{...starter,entry:{phase:'ready',managed:false}}}}).ingress).toBe('External')
})
