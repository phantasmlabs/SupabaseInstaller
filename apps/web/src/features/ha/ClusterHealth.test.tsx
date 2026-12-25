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
