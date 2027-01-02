import { loadFunctions, loadSecrets } from '@/app/projectTabs'
import { WorkspaceNavigation } from '@/components/app/WorkspaceNavigation'

export function FunctionsNavigation() {
  return <WorkspaceNavigation section="functions" groups={[
    {label:'Workspace', items:[['', 'Functions', loadFunctions], ['secrets', 'Secrets', loadSecrets]]},
  ]} />
}
