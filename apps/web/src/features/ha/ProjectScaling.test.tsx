import { QueryClient,QueryClientProvider } from '@tanstack/react-query'
import { fireEvent,render,screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { ProjectScaling } from './ProjectScaling'

const base = {enabled:false,template:'small',maxWorkers:1,budgetCents:500,upWindows:2,downWindows:8,cooldown:120}
const user = userEvent.setup()
const click = async(name:string)=> user.click(await screen.findByRole('button',{name}))
const approval='d'.repeat(64)
async function setup(mode='ok') {
  const commands:object[]=[]
  let policy={...base}
  let proposed=policy
  let configured=mode!=="new"
  vi.stubGlobal('fetch',vi.fn(async(url:string,init:RequestInit)=>{
    expect(url).toBe('/api/projects/ha.shop/servers')
    const req=JSON.parse(String(init.body))
    const {action,...draft}=req
    commands.push(req)
    if(action==='scalingStatus') return Response.json({policy:{enabled:true,minReplicas:1,maxReplicas:2,cpuPercent:60,maxWorkers:0,budgetCents:0}})
    if(mode==='missing') return Response.json({})
    if(action==='essApply') { policy=proposed;configured=true }
    if(action==='essPlan') proposed=draft
    return Response.json({ess:{policy,configured,estimatedCents:6,workers:0,region:'cn-hangzhou',reserved:mode==='over'?127224:mode==='partial'?100:0,monthlyCeiling:42408,ceiling:3,
      templates:[{label:'small',instanceType:'ecs.test',hourlyCents:57,nextReservation:42408},...(mode==='new'?[{label:'ecs.g7.large',instanceType:'ecs.g7.large',hourlyCents:70,nextReservation:12000}]:[])],
      preview:action==='essPlan'?{...proposed,approval,expires:mode==='expired'?1:Date.now()/1000+900}:undefined}})
  }))
  render(<QueryClientProvider client={new QueryClient()}><ProjectScaling name="Shop" projectId="ha.shop" refresh={vi.fn()}/></QueryClientProvider>)
  await click('Autoscaling')
  await screen.findByLabelText('Enable autoscaling')
  expect(commands).toEqual([{action:'scalingStatus'}])
  await user.click(screen.getByRole('tab',{name:'Servers'}))
  return commands
}

it('separates ESS previews from paid activation and redeploys only the reviewed values',async()=>{
  const commands=await setup()
  await user.click(await screen.findByLabelText('Automatic server scaling'))
  fireEvent.change(screen.getByLabelText('Monthly budget (¥)'),{target:{value:'424.08'}})
  await click('Preview changes')
  await click('Deploy policy')
  expect(commands.at(-1)).toEqual({action:'essPlan',...base,enabled:true,budgetCents:42408})
  expect(screen.getByText(/Request volume alone/)).toBeInTheDocument()
  await user.click(screen.getByLabelText(/I authorize automatic purchases/))
  await click('Deploy policy')
  await screen.findByText('Server scaling policy deployed.')
  expect(commands.at(-1)).toEqual({action:'essApply',approval})
  fireEvent.change(screen.getByLabelText('Max workers'),{target:{value:'2'}})
  await click('Preview changes')
  await screen.findByText('Redeploy policy')
  expect(screen.getByLabelText(/I authorize automatic purchases/)).not.toBeChecked()
  await click('Back')
  expect(screen.queryByText('Redeploy policy')).toBeNull()
  expect(screen.getByLabelText('Max workers')).toHaveValue(2)
  expect(commands.at(-1)).toEqual({action:'essPlan',...base,enabled:true,budgetCents:42408,maxWorkers:2})
})

it('never applies an expired server preview',async()=>{
  const commands=await setup('expired')
  await screen.findByLabelText('Automatic server scaling')
  await click('Preview changes')
  expect(await screen.findByRole('alert')).toHaveTextContent('Reopen')
  expect(commands).toHaveLength(3)
})

it('keeps application settings available without bound ESS',async()=>{
  await setup('missing')
  await screen.findByText('Alibaba Cloud ESS unavailable')
  await user.click(screen.getByRole('tab',{name:'Application'}))
  expect(await screen.findByLabelText('Enable autoscaling')).toBeVisible()
})

it('allows only a paused deployment when reservations exceed the ceiling',async()=>{
  const commands=await setup('over')
  await screen.findByText('Monthly limit exceeded')
  expect(screen.getByLabelText('Automatic server scaling')).toBeDisabled()
  expect(screen.getByLabelText('Worker template')).toHaveAttribute('readonly')
  await click('Preview changes')
  await click('Deploy paused')
  await screen.findByText('Server scaling policy deployed.')
  expect(commands.slice(-2)).toEqual([{action:'essPlan',...base},{action:'essApply',approval}])
})

it('requires room for both previous reservations and the next worker when enabling',async()=>{
  const commands=await setup('partial')
  await user.click(await screen.findByLabelText('Automatic server scaling'))
  fireEvent.change(screen.getByLabelText('Monthly budget (¥)'),{target:{value:'424.08'}})
  await click('Preview changes')
  expect(await screen.findByRole('alert')).toHaveTextContent('¥425.08')
  expect(commands).toHaveLength(2)
})

it('creates an empty group and reviews a different instance type without enabling purchases',async()=>{
  const commands=await setup('new')
  expect(await screen.findByLabelText('Automatic server scaling')).toBeDisabled()
  await click('Preview changes')
  await click('Create group')
  await screen.findByText('Server scaling policy deployed.')
  await user.selectOptions(screen.getByLabelText('Worker template'),'ecs.g7.large')
  expect(screen.getByLabelText('Automatic server scaling')).toBeDisabled()
  await click('Preview changes')
  expect(commands.at(-1)).toEqual({action:'essPlan',...base,template:'ecs.g7.large'})
  await click('Redeploy group')
  await screen.findByText('Server scaling policy deployed.')
  expect(screen.getByLabelText('Worker template')).toHaveValue('ecs.g7.large')
})
