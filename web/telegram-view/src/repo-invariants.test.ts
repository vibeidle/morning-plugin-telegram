import fs from 'node:fs'
import path from 'node:path'
import { describe, expect, it } from 'vitest'

const webRoot = path.resolve(__dirname, '..')

describe('web/telegram-view repository invariants', () => {
  it('forbids heavy UI/markdown packages outside morning-kit', () => {
    const pkg = JSON.parse(fs.readFileSync(path.join(webRoot, 'package.json'), 'utf8')) as {
      dependencies?: Record<string, string>
      devDependencies?: Record<string, string>
    }
    const allDeps = [
      ...Object.keys(pkg.dependencies ?? {}),
      ...Object.keys(pkg.devDependencies ?? {}),
    ]
    const forbidden = [/^@radix-ui\//, /^lucide-react$/, /^react-markdown$/, /^remark-/]
    const found = allDeps.filter((dep) => forbidden.some((re) => re.test(dep)))
    expect(found).toEqual([])
  })

  it('preserves single-chunk relative bundle configuration in vite.config.ts', () => {
    const viteConfig = fs.readFileSync(path.join(webRoot, 'vite.config.ts'), 'utf8')
    expect(viteConfig).toContain("base: './'")
    expect(viteConfig).toContain('cssCodeSplit: false')
    expect(viteConfig).toContain('inlineDynamicImports: true')
  })
})
