import { createContext, useContext, type ReactNode } from 'react'
import type { WorkerAccess } from './WorkerAccess'

const Checking = createContext(false)
export const useWorkerChecking = () => useContext(Checking)

// Preserve native file inputs across rechecks. A different grant or release
// must discard the entire draft, including the approval and write-only values.
export function WorkerSession({ projectId, access, checking, children }: {
  projectId: string; access: WorkerAccess; checking: boolean; children: ReactNode
}) {
  return <Checking.Provider key={JSON.stringify([projectId, access])} value={checking}>
    {children}
  </Checking.Provider>
}
