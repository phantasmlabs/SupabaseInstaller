import type { GetManualChunk } from 'rollup'

// Group the static dependencies of the dashboard, not the dynamic imports
// behind editors and dialogs. Leave login and its dependencies in the entry.
export function startupChunks(): GetManualChunk {
  const groups = new Map<string, string>()
  return (id, { getModuleIds, getModuleInfo }) => {
    if (!groups.size) {
      const ids = [...getModuleIds()]
      function include(module: string, group: string) {
        if (groups.has(module) || module.endsWith('.css')) return
        groups.set(module, group)
        for (const dep of getModuleInfo(module)?.importedIds ?? []) include(dep, group)
      }
      for (const file of ids) {
        // Keep shared field and focus primitives out of a late workspace-only
        // request. Editors and other Base UI components remain lazy.
        if (/\/node_modules\/(react|react-dom|react-router|react-router-dom|@tanstack\/react-query)\//.test(file)
          || /\/node_modules\/@base-ui\/(utils|react\/(floating-ui-react|field))\//.test(file)) {
          include(file, 'framework')
        }
      }
      for (const file of ids) {
        if (file.endsWith('/src/main.tsx')) include(file, 'entry')
      }
      for (const file of ids) {
        if (/\/src\/(app\/AppShell|features\/project\/(OverviewPage|ProjectLayout)|features\/projects\/ProjectsPage)\.tsx$/.test(file)) {
          include(file, 'workspace')
        }
      }
    }
    const chunk = groups.get(id)
    return chunk === 'entry' ? undefined : chunk
  }
}
