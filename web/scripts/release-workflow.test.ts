import { describe, expect, test } from 'bun:test'
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { spawnSync } from 'node:child_process'

interface ReleaseJob {
  if?: string
  needs?: string | string[]
  steps?: { name?: string; run?: string }[]
}

interface ReleaseWorkflow {
  jobs: Record<string, ReleaseJob>
}

const workflow = Bun.YAML.parse(
  readFileSync(new URL('../../.github/workflows/release.yml', import.meta.url), 'utf8'),
) as ReleaseWorkflow

const upstreamOnly = "${{ github.repository == 'luqman-v1/9router-go' }}"

describe('fork release isolation', () => {
  for (const job of ['docker', 'notify']) {
    test(`${job} only publishes from the canonical repository`, () => {
      expect(workflow.jobs[job].if).toBe(upstreamOnly)
    })
  }

  for (const job of ['channel', 'binaries']) {
    test(`${job} remains available to forks`, () => {
      expect(workflow.jobs[job].if).toBeUndefined()
    })
  }

  test('binary releases do not depend on upstream-only publishing jobs', () => {
    expect(workflow.jobs.binaries.needs).toBe('channel')
  })

  for (const repository of ['luqman-v1/9router-go', 'rickyrsyah/9router-go']) {
    test(`${repository} prerelease notes advertise its own artifacts`, () => {
      const directory = mkdtempSync(join(tmpdir(), 'release-notes-'))
      const notes = join(directory, 'notes.md')
      writeFileSync(join(directory, 'CHANGELOG.md'), '## [v1.9.19-exp.4]\n\n- Test release.\n')
      const step = workflow.jobs.binaries.steps?.find(step => step.name === 'Generate changelog')
      expect(step?.run).toBeDefined()
      const script = step!.run!
        .replaceAll('${{ needs.channel.outputs.prerelease }}', 'true')
        .replaceAll('/tmp/notes.md', '"$NOTES_OUTPUT"')
      try {
        const result = spawnSync('bash', ['-c', script], {
          cwd: directory,
          encoding: 'utf8',
          env: {
            ...process.env,
            GITHUB_REPOSITORY: repository,
            GITHUB_REF_NAME: 'v1.9.19-exp.4',
            REGISTRY_IMAGE: 'luqmenul/9router-go',
            NOTES_OUTPUT: notes,
          },
        })
        expect(result.status).toBe(0)
        const body = readFileSync(notes, 'utf8')
        expect(body).toContain('**Experimental build.**')
        if (repository === 'luqman-v1/9router-go') {
          expect(body).toContain('docker pull luqmenul/9router-go:1.9.19-exp.4')
        } else {
          expect(body).toContain("Download the matching binary from this fork's release assets below.")
          expect(body).not.toContain('docker pull')
        }
      } finally {
        rmSync(directory, { recursive: true, force: true })
      }
    })
  }
})
