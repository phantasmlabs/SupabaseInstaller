const assert = require('node:assert/strict')
const { execFileSync } = require('node:child_process')
const { existsSync, readFileSync } = require('node:fs')
const path = require('node:path')
const { performance } = require('node:perf_hooks')
const ts = require('typescript')

const baseline = process.argv[2]
if (!baseline) {
  console.error('Usage: node scripts/benchmark-web-log-window.cjs <baseline Git revision or file>')
  process.exit(1)
}

const root = path.resolve(__dirname, '..')
const beforeSource = existsSync(baseline)
  ? readFileSync(baseline, 'utf8')
  : execFileSync('git', ['show', `${baseline}:apps/web/src/features/project/FunctionLogsPage.tsx`], {
    cwd: root, encoding: 'utf8',
  })
const afterSource = readFileSync(path.join(root, 'apps/web/src/features/project/functionLogWindow.ts'), 'utf8')

function algorithms(source) {
  const start = source.indexOf('function mergeLogs(')
  assert.notEqual(start, -1, 'Expected mergeLogs in the benchmark source')
  const end = source.indexOf('function formatTimestamp(', start)
  const body = source.slice(start, end === -1 ? undefined : end).replace(/^export /gm, '')
  const declarations = ts.transpileModule(`const maxRetainedLogs = 2_000;\n${body}`, {
    compilerOptions: { target: ts.ScriptTarget.ES2022 },
  }).outputText
  return new Function(`${declarations}\nreturn { mergeLogs, limitUTF8 };`)()
}

const before = algorithms(beforeSource)
const after = algorithms(afterSource)
const logs = Array.from({ length: 2_000 }, (_, index) => ({
  id: (2_000 - index).toString(16).padStart(4, '0'),
  timestamp: `2026-09-04T12:00:00.${String(2_000 - index).padStart(9, '0')}Z`,
}))
const emptyPolls = [[], [], [], []]
const singleEvent = [[{ id: 'ffff', timestamp: '2026-09-04T12:00:01Z' }]]
const paste = ['é界abcd🔥'.repeat(512)]

function measure(operation, input, iterations) {
  function sample(count) {
    let checksum = 0
    const start = performance.now()
    for (let index = 0; index < count; index++) {
      checksum += operation(input[index % input.length]).length
    }
    const elapsed = performance.now() - start
    assert(checksum > 0)
    return elapsed * 1e6 / count
  }
  sample(Math.min(iterations, 5_000))
  const samples = Array.from({ length: 7 }, () => sample(iterations)).sort((a, b) => a - b)
  return samples[Math.floor(samples.length / 2)]
}

for (const [name, run, input, beforeIterations, afterIterations] of [
  ['Empty poll with 2,000 retained events', (fn) => (page) => fn.mergeLogs(logs, page), emptyPolls, 250, 1_000_000],
  ['Single new event with 2,000 retained events', (fn) => (page) => fn.mergeLogs(logs, page), singleEvent, 250, 5_000],
  ['UTF-8 limit on a 4,096 UTF-16-unit paste', (fn) => (value) => fn.limitUTF8(value, 256), paste, 100, 5_000],
]) {
  assert.deepEqual(run(before)(input[0]), run(after)(input[0]))
  const oldTime = measure(run(before), input, beforeIterations)
  const newTime = measure(run(after), input, afterIterations)
  console.log(`${name}: ${(oldTime / 1e3).toFixed(2)} → ${(newTime / 1e3).toFixed(3)} µs (${(oldTime / newTime).toFixed(2)}×)`)
}
