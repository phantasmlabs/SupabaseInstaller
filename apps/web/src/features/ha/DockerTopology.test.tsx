import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { DockerTopology } from './DockerTopology'
import type { Snapshot } from './ElasticPanel'

it('follows the current writer and separates proxy placement from the Manager pair', async () => {
  const user = userEvent.setup()
  const s: Snapshot = {
    runtime: 'docker', application: 'lab', namespace: 'docker', cluster: 'lab', at: 1, stale: false,
    signal: 'hold', reason: '', pending: 0, services: [], events: [],
    nodes: ['a','b','worker-1'].map((name,i) => ({name, control:false, ready:true, schedulable:i===2,
      workloads:[{role:i===2?'manager':'postgres',ready:1,running:1}]})),
    infrastructure:[{role:'managerBackend',desired:2,instances:['one','two']}],
    database:{pool:'pg',primary:'a',replicas:['b'],phase:'streaming',failures:0,links:[{name:'b',mode:'sync',lag:0}]},
  }
  const {rerender}=render(<DockerTopology snapshot={s}/>)
  expect(screen.getByRole('button',{name:'a replicates to b'})).toHaveTextContent('Sync · 0 B')
  await user.click(screen.getByRole('button',{name:/Manager 2\/2/}))
  expect(screen.getByText(/one · two/)).toBeVisible()
  expect(screen.getByRole('button',{name:'Panel proxy'})).toBeVisible()
  rerender(<DockerTopology snapshot={{...s,database:{...s.database!,primary:'b',replicas:['a'],links:[{name:'a',mode:'async',lag:4}]}}}/>)
  expect(screen.getByRole('button',{name:'b replicates to a'})).toHaveTextContent('Async · 4 B')
  await user.click(screen.getByRole('button',{name:'Nodes'}))
  expect(screen.queryByText('Traffic')).toBeNull()
})

it('keeps mixed V3 nodes visible in both layers without fabricating Docker capacity', async () => {
  const user = userEvent.setup()
  render(<DockerTopology snapshot={{
    runtime:'k3s', application:'lab', namespace:'lab', cluster:'v3', at:1, stale:false, signal:'hold', reason:'', pending:0, events:[],
    nodes:[{name:'testserver', ready:true, schedulable:true, control:true, workloads:[{role:'rest',running:1,ready:1}]}],
    services:[{role:'rest',desired:1,ready:1,rps:null,managed:false}],
    database:{pool:'pg',primary:'testserver',replicas:[],phase:'healthy',failures:0},
  }}/>)
  expect(screen.getAllByRole('button',{name:/testserver/})).toHaveLength(2)
  expect(screen.queryByText(/Auto · Worker 3/)).not.toBeInTheDocument()
  await user.click(screen.getByRole('button',{name:'Services'}))
  expect(screen.getByRole('button',{name:/REST API/})).toBeVisible()
})

it('shows observed mixed-node database containers separately from replication health', () => {
  render(<DockerTopology snapshot={{
    runtime:'k3s', application:'lab', namespace:'lab', cluster:'v3', at:1, stale:false, signal:'hold', reason:'', pending:0, events:[],
    nodes:[
      {name:'a', ready:true, schedulable:true, control:true, workloads:[{role:'postgres',running:1,ready:1}]},
      {name:'b', role:'mixed', ready:true, schedulable:true, control:true, workloads:[
        {role:'rest',running:1,ready:1}, {role:'postgres',running:1,ready:1}, {role:'pgbouncer',running:0,ready:0},
      ]},
    ],
    services:[], database:{pool:'pg',primary:'a',replicas:['b'],phase:'degraded',failures:0,links:[{name:'b',mode:'Unconfirmed',lag:null}]},
  }}/>)
  expect(screen.getAllByRole('button',{name:'PgBouncer · Not running'})).toHaveLength(2)
  expect(screen.getByRole('button',{name:'a replicates to b'})).toHaveTextContent('Unconfirmed · Lag unknown')
  expect(screen.getAllByRole('button',{name:'PostgreSQL'})).toHaveLength(4)
})
