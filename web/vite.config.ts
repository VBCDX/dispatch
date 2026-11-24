import tailwindcss from '@tailwindcss/vite'
import react from '@vitejs/plugin-react'
import { existsSync, readFileSync } from 'node:fs'
import { defineConfig } from 'vitest/config'

// The coverage gate's exclusions live in ../ci/coverage-exclusions, one file
// for Go and web, each line a path, a space or tab, then its reason. Only
// web/ lines apply here (ci/covergate checks them but applies only the
// others); a line without a reason fails the run, as it does for Go.
export function webExclusions(text: string): string[] {
  const out: string[] = []
  text.split('\n').forEach((raw, i) => {
    const line = raw.trim()
    if (line === '' || line.startsWith('#') || !line.startsWith('web/')) return
    const sp = line.search(/[ \t]/)
    const path = sp < 0 ? line : line.slice(0, sp)
    if (sp < 0 || line.slice(sp).trim() === '') {
      throw new Error(`coverage-exclusions:${i + 1}: ${path} has no reason; every exclusion says why`)
    }
    const rel = path.slice('web/'.length)
    out.push(rel.endsWith('/') ? `${rel}**` : rel)
  })
  return out
}

// The image build copies web/ alone, with no ../ci. Without the file
// nothing is excluded, which only makes the gate stricter.
function exclusionsText(): string {
  const file = new URL('../ci/coverage-exclusions', import.meta.url)
  return existsSync(file) ? readFileSync(file, 'utf8') : ''
}

export type Floor = { lines: number; branches: number; functions: number; statements: number }
const metrics = ['lines', 'branches', 'functions', 'statements'] as const

// webFloor reads ../ci/coverage-floor-web: one "<metric> <percent>" line for
// each of lines, branches, functions and statements, # comments allowed.
// Anything missing, repeated, unknown or outside 0-100 (NaN included) is
// an error, never a lower floor. The floor only rises; 100 is the target.
export function webFloor(text: string): Floor {
  const got: Partial<Floor> = {}
  text.split('\n').forEach((raw, i) => {
    const line = raw.trim()
    if (line === '' || line.startsWith('#')) return
    const [name, value, ...rest] = line.split(/[ \t]+/)
    const n = Number(value)
    if (!(metrics as readonly string[]).includes(name) || rest.length > 0 || value === undefined || !(n >= 0 && n <= 100)) {
      throw new Error(`coverage-floor-web:${i + 1}: want "<lines|branches|functions|statements> <0-100>"`)
    }
    if (name in got) {
      throw new Error(`coverage-floor-web:${i + 1}: ${name} is set twice`)
    }
    got[name as keyof Floor] = n
  })
  for (const m of metrics) {
    if (got[m] === undefined) {
      throw new Error(`coverage-floor-web: no ${m} floor`)
    }
  }
  return got as Floor
}

// Read only when vitest runs (mode test), and required then: tests with no
// floor would pass at any coverage. The image build never reads it.
function floorText(): string {
  return readFileSync(new URL('../ci/coverage-floor-web', import.meta.url), 'utf8')
}

// The build lands in web/dist, which the Go binary embeds. In development,
// `npm run dev` proxies the API, sign-in routes and WebSocket to a Dispatch
// server on 127.0.0.1:8080 (its default address), so cookies stay same-origin.
const backend = process.env.DISPATCH_DEV_BACKEND ?? 'http://127.0.0.1:8080'

export default defineConfig(({ mode }) => ({
  plugins: [react(), tailwindcss()],
  build: { outDir: 'dist', emptyOutDir: true },
  test: {
    coverage: {
      provider: 'v8',
      include: ['src/**'],
      exclude: ['src/**/*.test.ts', ...webExclusions(exclusionsText())],
      reporter: ['text'],
      thresholds: mode === 'test' ? webFloor(floorText()) : undefined,
    },
  },
  server: {
    proxy: {
      '/api/ws': { target: backend, ws: true },
      '/api': backend,
      '/auth': backend,
    },
  },
}))
