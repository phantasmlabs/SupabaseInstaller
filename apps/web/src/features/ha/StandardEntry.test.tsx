import { render, screen, fireEvent, waitFor } from '@testing-library/react'
import { StandardEntry } from './StandardEntry'
import type { ProjectServersState } from './AddServer'

function inventory(): ProjectServersState {
  return {
    cluster:'east', busy:false, ssh:true,
    nodes:['a','b','c'].map((name,i)=>({name,uid:'uid-'+name,ip:'10.0.0.'+(10+i),
      role:i===2?'witness':i===1?'mixed':'primary',ready:true,control:true})),
    starter:{primary:'a',standby:'b',witness:'c',synchronous:true,phase:'protected',available:false,
      automatic:true,entry:{phase:'available'}},
  }
}

it('only offers standard ingress for three protected ready voters', () => {
  const {rerender} = render(<StandardEntry projectId="shop" data={inventory()} refresh={vi.fn()}/>)
  expect(screen.getByRole('button',{name:'Deploy HAProxy'})).toBeTruthy()
  for(const change of [
    (s: ProjectServersState)=>{s.nodes[1].ready=false},
    (s: ProjectServersState)=>{s.nodes[2].uid=undefined},
    (s: ProjectServersState)=>{s.starter!.automatic=false},
    (s: ProjectServersState)=>{s.starter!.synchronous=false},
    (s: ProjectServersState)=>{s.starter!.witness='b'},
    (s: ProjectServersState)=>{s.starter!.entry=undefined},
    (s: ProjectServersState)=>{s.starter!.entry={phase:'blocked'}},
  ]) {
    const data = inventory()
    change(data)
    rerender(<StandardEntry projectId="shop" data={data} refresh={vi.fn()}/>)
    expect(screen.queryByRole('button')).toBeNull()
  }
})

it('binds the action to the witness UID and keeps public failover separate', async () => {
  const data = inventory()
  const result = inventory()
  result.starter!.entry = {phase:'ready',address:'internal.svc'}
  const send = vi.fn(async () => Response.json(result))
  vi.stubGlobal('fetch',send)
  const refresh = vi.fn()
  const {rerender} = render(<StandardEntry projectId="shop" data={data} refresh={refresh}/>)
  fireEvent.click(screen.getByRole('button'))
  expect(screen.getByRole('button')).toHaveProperty('disabled',true)
  await waitFor(()=>expect(refresh).toHaveBeenCalledOnce())
  expect(send).toHaveBeenCalledWith('/api/projects/shop/servers',expect.objectContaining({
    method:'POST',body:JSON.stringify({action:'entryDeploy',uid:'uid-c'})
  }))
  rerender(<StandardEntry projectId="shop" data={result} refresh={refresh}/>)
  expect(screen.getByText('internal.svc')).toBeTruthy()
  expect(screen.getByText(/Public failover unverified/)).toBeTruthy()
  expect(screen.queryByRole('button')).toBeNull()
})

it('distinguishes a live VIP lease from verified public routing', () => {
  const data = inventory()
  data.starter!.entry = {phase:'ready',managed:true,vip:'10.0.0.20',holder:'c'}
  render(<StandardEntry projectId="shop" data={data} refresh={vi.fn()}/>)
  expect(screen.getByText('10.0.0.20')).toBeTruthy()
  expect(screen.getByText('c')).toBeTruthy()
  expect(screen.getByText('Public failover unverified')).toBeTruthy()
  expect(screen.getByRole('button',{name:'Sync gateways'})).toBeTruthy()
})

it('identifies a private HaVip without claiming that the EIP has failed over', () => {
  const data = inventory()
  data.starter!.entry = {phase:'ready',vipMode:'aliyun-havip',vip:'10.0.0.10',holder:'witness'}
  render(<StandardEntry projectId="shop" data={data} refresh={vi.fn()}/>)
  expect(screen.getByText(/Alibaba Cloud HaVip/)).toBeTruthy()
  expect(screen.getByText('10.0.0.10')).toBeTruthy()
  expect(screen.getByText(/Public failover unverified/)).toBeTruthy()
})
