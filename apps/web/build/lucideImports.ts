import { readFile, realpath } from 'node:fs/promises'
import { createRequire } from 'node:module'
import { dirname, isAbsolute, relative, resolve } from 'node:path'
import { normalizePath, type Plugin } from 'vite'

export function lucideImports(): Plugin {
  const icons = new Map<string, string>()
  let root = ''
  let physicalRoot = ''
  let enabled = false

  return {
    name: 'lucide-imports',
    apply: 'build',
    async configResolved(config) {
      root = normalizePath(config.root)
      const hasAlias = config.resolve.alias.some(({ find }) =>
        typeof find === 'string' ? find === 'lucide-react' : 'lucide-react'.search(find) !== -1,
      )
      enabled = !config.build.sourcemap && !config.build.ssr && !hasAlias &&
        config.resolve.mainFields.includes('module')
      if (enabled) physicalRoot = normalizePath(await realpath(root))
    },
    async buildStart() {
      icons.clear()
      if (!enabled) return
      // Resolve the package metadata without asking Rollup to load its entry graph.
      const require = createRequire(resolve(root, 'package.json'))
      let manifestPath: string
      try {
        manifestPath = require.resolve('lucide-react/package.json')
      } catch {
        return
      }
      const manifest: { module?: string; exports?: unknown; browser?: unknown; sideEffects?: boolean } =
        JSON.parse(await readFile(manifestPath, 'utf8'))
      if (!manifest.module || manifest.exports || manifest.browser || manifest.sideEffects !== false) return
      const entry = resolve(dirname(manifestPath), manifest.module)

      // Resolve the same public names as the installed package, including aliases.
      // Leave exports other than direct icon re-exports to normal module resolution.
      this.addWatchFile(manifestPath)
      this.addWatchFile(entry)
      const barrel = this.parse(await readFile(entry, 'utf8'))
      for (const declaration of barrel.body) {
        if (declaration.type !== 'ExportNamedDeclaration') continue
        const source = declaration.source?.value
        if (typeof source !== 'string' || !source.startsWith('./icons/')) continue
        for (const specifier of declaration.specifiers) {
          if (specifier.local.type === 'Identifier' && specifier.local.name === 'default' && specifier.exported.type === 'Identifier') {
            icons.set(specifier.exported.name, resolve(dirname(entry), source))
          }
        }
      }
    },
    transform(code, id) {
      const isSource = id.startsWith(`${root}/src/`) || id.startsWith(`${physicalRoot}/src/`)
      if (!icons.size || !isSource || !/\.[jt]sx?$/.test(id) || !code.includes('lucide-react')) return

      let result = ''
      let offset = 0
      for (const declaration of this.parse(code).body) {
        if (declaration.type !== 'ImportDeclaration' || declaration.source.value !== 'lucide-react' ||
            !declaration.specifiers.length || declaration.attributes?.length) continue
        if (!('start' in declaration) || typeof declaration.start !== 'number' ||
            !('end' in declaration) || typeof declaration.end !== 'number') continue
        const imports: string[] = []
        for (const specifier of declaration.specifiers) {
          if (specifier.type !== 'ImportSpecifier' || specifier.imported.type !== 'Identifier') break
          const icon = icons.get(specifier.imported.name)
          if (!icon) break
          const path = normalizePath(relative(dirname(id), icon))
          if (isAbsolute(path)) break
          imports.push(`import ${specifier.local.name} from ${JSON.stringify(path.startsWith('.') ? path : './' + path)};`)
        }
        if (imports.length !== declaration.specifiers.length) continue
        result += code.slice(offset, declaration.start) + imports.join('\n')
        offset = declaration.end
      }
      if (offset) return { code: result + code.slice(offset), map: null }
    },
  }
}
