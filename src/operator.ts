#!/usr/bin/env node
import { chmod, lstat, mkdir, rm } from 'node:fs/promises'
import { createServer, request as httpRequest } from 'node:http'
import { connect } from 'node:net'
import { dirname } from 'node:path'
import { fileURLToPath } from 'node:url'
import { isPublicHttpsOrigin, loadRuntimeConfig } from './runtime-config.ts'
import { WorkerError } from './worker-policy.ts'
import { httpTimingDefaults } from './operational-settings.ts'
import { abortable } from './deadline.ts'

export type OperatorCommand = {
  command: 'status' | 'update' | 'rollback' | 'creepjs' | 'sannysoft' | 'check-vpn'
  role?: 'browser' | 'http'
  waitMs?: number
  downloadOnly?: boolean
  outsideWindow?: boolean
  authorizedOrigins?: string[]
}

export async function createOperatorServer(
  path: string,
  timeoutMs: number,
  execute: (command: OperatorCommand, signal: AbortSignal) => Promise<unknown>,
  timing = httpTimingDefaults,
) {
  await mkdir(dirname(path), { recursive: true, mode: 0o700 })
  const directory = await lstat(dirname(path))
  if (!directory.isDirectory() || directory.uid !== process.getuid?.())
    throw new Error('Control directory is not owned by this worker')
  await chmod(dirname(path), 0o700)
  try {
    const stat = await lstat(path)
    if (!stat.isSocket() || stat.uid !== process.getuid?.())
      throw new Error('Control socket is not owned by this worker')
    const alive = await new Promise<boolean>((resolve, reject) => {
      const socket = connect(path)
      socket.once('connect', () => {
        socket.destroy()
        resolve(true)
      })
      socket.once('error', (error: NodeJS.ErrnoException) => {
        if (error.code === 'ECONNREFUSED') resolve(false)
        else reject(error)
      })
    })
    if (alive) throw new Error('Another worker already owns the browser control socket')
    await rm(path)
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code !== 'ENOENT') throw error
  }
  const server = createServer((request, response) => {
    const cancellation = new AbortController()
    response.once('close', () => {
      if (!response.writableEnded) cancellation.abort(new WorkerError('CANCELLED', 'Operator disconnected', 499))
    })
    response.setHeader('Content-Type', 'application/json')
    const send = (status: number, value: unknown) => {
      if (!response.destroyed && !response.writableEnded) response.writeHead(status).end(JSON.stringify(value))
    }
    void (async () => {
      if (request.method !== 'POST' || request.url !== '/control')
        throw new WorkerError('NOT_FOUND', 'Unknown command', 404)
      const chunks: Buffer[] = []
      let size = 0
      for await (const chunk of request) {
        const buffer = Buffer.from(chunk as Uint8Array)
        size += buffer.length
        if (size > 16384) throw new WorkerError('INVALID_COMMAND', 'Command body exceeds 16 KiB', 413)
        chunks.push(buffer)
      }
      let command: unknown
      try {
        command = JSON.parse(Buffer.concat(chunks).toString()) as unknown
      } catch {
        throw new WorkerError('INVALID_COMMAND', 'Command body must be JSON', 400)
      }
      if (
        !command ||
        typeof command !== 'object' ||
        !('command' in command) ||
        typeof command.command !== 'string' ||
        !['status', 'update', 'rollback', 'creepjs', 'sannysoft', 'check-vpn'].includes(command.command) ||
        Object.keys(command).some(
          (key) => !['command', 'downloadOnly', 'outsideWindow', 'authorizedOrigins', 'role', 'waitMs'].includes(key),
        ) ||
        ('waitMs' in command &&
          (typeof command.waitMs !== 'number' ||
            !Number.isSafeInteger(command.waitMs) ||
            command.waitMs < 0 ||
            command.waitMs > timeoutMs)) ||
        ('role' in command && !['browser', 'http'].includes(command.role as string)) ||
        ('downloadOnly' in command && typeof command.downloadOnly !== 'boolean') ||
        ('outsideWindow' in command && typeof command.outsideWindow !== 'boolean') ||
        ('authorizedOrigins' in command &&
          (!Array.isArray(command.authorizedOrigins) ||
            command.authorizedOrigins.length > 100 ||
            !command.authorizedOrigins.every(isPublicHttpsOrigin)))
      )
        throw new WorkerError('INVALID_COMMAND', 'Unknown command', 400)
      const timer = setTimeout(
        () => cancellation.abort(new WorkerError('OPERATOR_TIMEOUT', 'Operator command deadline exceeded', 504)),
        timeoutMs,
      )
      try {
        cancellation.signal.throwIfAborted()
        send(200, await abortable(execute(command as OperatorCommand, cancellation.signal), cancellation.signal))
      } finally {
        clearTimeout(timer)
      }
    })().catch((error: unknown) => {
      if (error instanceof WorkerError && error.retryAfterMs && !response.destroyed && !response.headersSent)
        response.setHeader('Retry-After', String(Math.ceil(error.retryAfterMs / 1000)))
      send(error instanceof WorkerError ? error.status : 500, {
        error:
          error instanceof WorkerError
            ? { code: error.code, message: error.message, retryAfterMs: error.retryAfterMs }
            : { code: 'OPERATOR_FAILED', message: 'Operator command failed' },
      })
    })
  })
  server.requestTimeout = timeoutMs
  server.headersTimeout = Math.min(timeoutMs, timing.headersTimeoutMs)
  server.keepAliveTimeout = timing.keepAliveTimeoutMs
  await new Promise<void>((resolve, reject) => {
    server.once('error', reject)
    server.listen(path, () => {
      server.off('error', reject)
      resolve()
    })
  })
  await chmod(path, 0o600)
  return {
    close: async () => {
      server.closeAllConnections()
      await new Promise<void>((resolve) => server.close(() => resolve()))
      await rm(path, { force: true })
    },
  }
}

async function main(): Promise<void> {
  const [command, ...flags] = process.argv.slice(2)
  if (
    !command ||
    !['status', 'update', 'rollback', 'creepjs', 'sannysoft', 'check-vpn'].includes(command) ||
    flags.some(
      (flag) =>
        !['--download-only', '--outside-window', '--role=browser', '--role=http'].includes(flag) &&
        !flag.startsWith('--authorized-origin=') &&
        !/^--wait-ms=\d+$/.test(flag),
    )
  )
    throw new Error(
      'Use check-vpn [--role=browser|http], status, update [--download-only] [--outside-window], rollback [--outside-window], or a diagnostic with --authorized-origin=https://…',
    )
  const config = await loadRuntimeConfig()
  const body = JSON.stringify({
    command,
    ...(command === 'check-vpn'
      ? {
          role: flags.includes('--role=http') ? 'http' : 'browser',
          waitMs: Math.min(
            Number(flags.find((flag) => flag.startsWith('--wait-ms='))?.slice(10) ?? 0),
            config.chromler.http.controlTimeoutMs,
          ),
        }
      : {}),
    downloadOnly: flags.includes('--download-only'),
    outsideWindow: flags.includes('--outside-window'),
    authorizedOrigins: flags
      .filter((flag) => flag.startsWith('--authorized-origin='))
      .map((flag) => flag.slice('--authorized-origin='.length)),
  })
  const result = await new Promise<unknown>((resolve, reject) => {
    const call = httpRequest(
      {
        socketPath: config.chromler.statePath + '.sock',
        path: '/control',
        method: 'POST',
        signal: AbortSignal.timeout(config.chromler.http.controlTimeoutMs),
        headers: { 'Content-Type': 'application/json', 'Content-Length': Buffer.byteLength(body) },
      },
      (response) => {
        const chunks: Buffer[] = []
        response.on('data', (chunk: Buffer) => chunks.push(chunk))
        response.on('error', reject)
        response.on('end', () => {
          try {
            const value = JSON.parse(Buffer.concat(chunks).toString()) as unknown
            if (response.statusCode !== 200) process.exitCode = 1
            resolve(value)
          } catch (error) {
            reject(error)
          }
        })
      },
    )
    call.on('error', reject)
    call.end(body)
  })
  console.log(JSON.stringify(result, null, 2))
  if (result && typeof result === 'object' && 'overallResult' in result && result.overallResult !== 'PASS')
    process.exitCode = 1
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  void main().catch(() => {
    console.error('Operator command failed; check the running worker and local control socket')
    process.exitCode = 1
  })
}
