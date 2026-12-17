// @vitest-environment node
import { mkdtemp, mkdir, realpath, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { dirname, join } from 'node:path'
import { build, normalizePath } from 'vite'
import { lucideImports } from '../../build/lucideImports'

const cases = [
  { source: 'export { Check as result, CheckIcon, Arrow } from "lucide-react"', visitedBarrel: true },
  { source: 'import { Check as result, CheckIcon, Arrow } from "lucide-react"; export { result, CheckIcon, Arrow }', visitedBarrel: false },
  { source: 'import { Check, utility as result } from "lucide-react"; export { Check, result }', visitedBarrel: true },
  { source: 'import * as icons from "lucide-react"; export const result = icons.Check', visitedBarrel: true },
  { source: 'import { Check as result } from "lucide-react"; export { result }', visitedBarrel: true, sourcemap: true },
  { source: 'import { Check as result } from "lucide-react"; export { result }', visitedBarrel: false, alias: true },
  { source: 'import { Check as result } from "lucide-react"; export { result }', visitedBarrel: true, sideEffects: true },
]

it.each(cases)('preserves published bindings with barrel visited=$visitedBarrel for $source', async ({ source, visitedBarrel, sourcemap, alias, sideEffects }) => {
  const root = await mkdtemp(join(tmpdir(), 'lucide-imports-test-'))
  const transformed = new Set<string>()
  try {
    const files = {
      'src/entry.js': source,
      'src/alternate.js': 'export const Check = "resolved by alias"',
      'node_modules/lucide-react/package.json': JSON.stringify({ name: 'lucide-react', module: './dist/index.js', sideEffects: Boolean(sideEffects) }),
      'node_modules/lucide-react/dist/index.js': [
        'export { default as Check, default as CheckIcon } from "./icons/check.js"',
        'export { default as Arrow } from "./icons/arrow.js"',
        'export { default as Unused } from "./icons/unused.js"',
        'export const utility = "utility"',
      ].join('\n'),
      'node_modules/lucide-react/dist/icons/check.js': 'export default "check"',
      'node_modules/lucide-react/dist/icons/arrow.js': 'export default "arrow"',
      'node_modules/lucide-react/dist/icons/unused.js': 'export default "unused"',
    }
    for (const [file, content] of Object.entries(files)) {
      const path = join(root, file)
      await mkdir(dirname(path), { recursive: true })
      await writeFile(path, content)
    }

    const result = await build({
      root,
      configFile: false,
      logLevel: 'silent',
      resolve: alias ? { alias: { 'lucide-react': join(root, 'src/alternate.js') } } : undefined,
      plugins: [
        lucideImports(),
        { name: 'count-icon-modules', transform(_code, id) { transformed.add(id) } },
      ],
      build: {
        lib: { entry: join(root, 'src/entry.js'), formats: ['es'], fileName: 'entry' },
        write: false,
        minify: false,
        sourcemap,
      },
    })

    const output = Array.isArray(result) ? result[0] : result
    if (!output || !('output' in output)) throw new Error('Expected a Rollup output')
    const entry = output.output.find((item) => item.type === 'chunk')
    if (!entry || entry.type !== 'chunk') throw new Error('Expected an entry chunk')
    const url = `data:text/javascript;base64,${Buffer.from(entry.code).toString('base64')}`
    const exported = await import(/* @vite-ignore */ url) as Record<string, unknown>
    expect(exported.result).toBe(alias ? 'resolved by alias' : source.includes('utility') ? 'utility' : 'check')
    if (source.includes('CheckIcon')) {
      expect(exported.CheckIcon).toBe('check')
      expect(exported.Arrow).toBe('arrow')
    }
    const resolvedRoot = await realpath(root)
    for (const file of ['index.js', 'icons/unused.js']) {
      expect(transformed.has(normalizePath(join(resolvedRoot, 'node_modules/lucide-react/dist', file)))).toBe(visitedBarrel)
    }
  } finally {
    await rm(root, { recursive: true, force: true })
  }
})
