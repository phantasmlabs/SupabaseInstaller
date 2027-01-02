import { render, screen } from '@testing-library/react'
import { ClusterHealth, healthBlocked } from './ClusterHealth'
import { capabilities } from '../projects/Capabilities'
import type { ProjectServersState } from './AddServer'

const data: ProjectServersState = {
  cluster:'c',busy:false,ssh:true,nodes:['a','b'].map(name=>({name,ip:name,ready:true})),
  starter:{phase:'awaiting-witness',primary:'a',standby:'b',automatic:false,synchronous:true,available:true},
  health:{at:Math.floor(Date.now()/1000),quorum:'ready',voters:2,controller:'disabled',
    writer:'a',sync:1,expected:1,gateway:'ready',external:'failed'},
}

it('keeps a healthy pair separate from failover and an external outage',()=>{
  render(<ClusterHealth data={data}/>)
  for (const value of ['Confirmed · 2 registered','Disabled','a','1 / 1 verified','Ready','Failed'])
    expect(screen.getByText(value)).toBeInTheDocument()
  expect(capabilities({mode:'K', live:data}).automatic).toBe(false)
})

it('does not infer missing signals or keep stale verification visible',()=>{
  const {rerender} = render(<ClusterHealth data={{...data,health:undefined}}/>)
  expect(screen.getAllByText('Unknown')).toHaveLength(6)
  rerender(<ClusterHealth data={{...data,health:{...data.health!,at:1}}}/>)
  expect(screen.getByText('Stale sample')).toBeInTheDocument()
  expect(screen.queryByText('Ready')).toBeNull()
  const blocked = {...data,health:{...data.health!,blocked:'writer' as const}}
  rerender(<ClusterHealth data={blocked}/>)
  expect(screen.getByRole('alert')).toHaveTextContent('Database writer')
  expect(healthBlocked(blocked)).toBe(true)
})

it('shows only fresh topology and separates unknown demand from measured zero',()=>{
  const health={...data.health!,alerts:['connections'],operations:{
    diskFree:20,used:11,usable:97,peak:74,lagBytes:0,overBudget:false,signals:{restRps:0,storageBacklog:0},
    workloads:[{name:'shop-rest',desired:2,pods:[{pod:'shop-rest-abc',node:'a',ready:true,
      services:['shop-rest'],containers:[{name:'rest',digest:'sha256:'+'f'.repeat(64),ready:true,restarts:0}]}]}]}}
  const {rerender}=render(<ClusterHealth data={{...data,health}}/>)
  expect(screen.getByText('shop-rest · 1/2 ready')).toBeInTheDocument()
  expect(screen.getByText('REST req/s').nextElementSibling).toHaveTextContent('0')
  expect(screen.getByText('Storage jobs ready').nextElementSibling).toHaveTextContent('Unknown')
  expect(screen.getByText('Storage TCP backlog').nextElementSibling).toHaveTextContent('0')
  expect(screen.getByRole('alert')).toHaveTextContent('pool queues')
  rerender(<ClusterHealth data={{...data,health:{...health,at:1}}}/>)
  expect(screen.queryByText('shop-rest-abc')).toBeNull()
})

it('allows only consistent automatic failover observations across the clock and identity boundaries', () => {
  const now = 1800000000
  const clock = vi.spyOn(Date, 'now').mockReturnValue(now*1000)
  const starter = {...data.starter!, automatic:true}
  const offsets = [-61, -60, 0, 5, 6]
  try {
    for (const age of offsets)
    for (const renewal of offsets)
    for (const holder of ['a','b','other',undefined])
    for (const writer of ['a','b',undefined])
    for (const voters of [2,3])
    for (const sync of [0,1])
    for (const quorum of ['ready','failed','unknown'] as const) {
      const health = {...data.health!,at:now+age,heartbeat:now+renewal,quorum,voters,writer,sync,
        controller:'recorded' as const,holder,term:1}
      const valid = [-60,0,5].includes(age) && [-60,0,5].includes(renewal) &&
        (holder === 'a' || holder === 'b') && writer === 'a' && voters === 3 && sync === 1 && quorum === 'ready'
      expect(healthBlocked({...data,starter,health}),JSON.stringify(health)).toBe(!valid)
    }
  } finally {
    clock.mockRestore()
  }
})

it('withdraws service selections for stale, busy and blocked observations', () => {
  const {rerender} = render(<ClusterHealth application="shop" data={data}/>)
  const database = () => screen.getByText('Postgres database').closest('tr')
  expect(database()).toHaveTextContent('Enabled')
  for (const state of [{...data,busy:true},{...data,health:{...data.health!,at:1}},
    {...data,health:{...data.health!,blocked:'identity' as const}}, undefined]) {
    rerender(<ClusterHealth application="shop" data={state}/>)
    expect(database()).toHaveTextContent('Not reported')
    expect(screen.queryByText('0 enabled')).toBeNull()
  }
})
