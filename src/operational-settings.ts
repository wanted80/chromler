/** Milliseconds unless a field explicitly names a different unit. Runtime edits require a worker restart. */
export const requestDefaults = {
  crawlDeadlineMs: 420000,
  navigationTimeoutMs: 45000,
  maxRequestTimeoutMs: 60000,
  processingAllowanceMs: 15000,
  maxNavigationAttempts: 3,
  schedulerIntervalMs: 100,
  queueFullRetryMs: 2000,
  rateLimitCooldownMs: 60000,
  challengeCooldownMs: 60000,
}

export const browserTimingDefaults = {
  launchTimeoutMs: 30000,
  protocolTimeoutMs: 180000,
  closeTimeoutMs: 5000,
  windowTimeoutMs: 5000,
  documentTimeoutMs: 10000,
  networkIdleTimeMs: 500,
  retryDelayMs: 1000,
  maxRetryDelayMs: 120000,
}

export const verificationDefaults = {
  healthTimeoutMs: 3000,
  lookupTimeoutMs: 10000,
  metadataTimeoutMs: 3000,
  deniedCooldownMs: 60000,
  statusIntervalMs: 10000,
}

export const vpnMetadataDefaults = {
  healthIntervalMs: 10000,
  recoveryDelayMs: 60000,
  revalidateMs: 30000,
  maxAgeMs: 60000,
  requestTimeoutMs: 15000,
  retryInitialMs: 60000,
  retryMaxMs: 300000,
  ipifyIntervalMs: 1000,
  ifconfigIntervalMs: 60000,
}

export const recoveryDefaults = {
  enabled: false,
  cycleTimeoutMs: 330000,
  tunnelSettleMs: 240000,
  maxReselections: 3,
  maxOriginRecoveryCycles: 3,
  originFailureCooldownMs: 86400000,
  reconnectTimeoutMs: 60000,
  pollIntervalMs: 1000,
  reselectionDelayMs: 5000,
  backoffMs: 300000,
  cooldownMs: 300000,
  rejectedExitRetentionMs: 86400000,
  controlTimeoutMs: 5000,
}

export const updateDefaults = {
  enabled: true,
  automatic: true,
  weekday: 4,
  time: '07:00',
  timezone: 'Europe/Rome',
  windowMs: 900000,
  interruptionMs: 300000,
  downloadTimeoutMs: 300000,
  drainTimeoutMs: 120000,
  compatibilityTimeoutMs: 60000,
  rollbackTimeoutMs: 60000,
  pollIntervalMs: 30000,
}

export const httpTimingDefaults = {
  requestTimeoutMs: 15000,
  headersTimeoutMs: 10000,
  keepAliveTimeoutMs: 5000,
  controlTimeoutMs: 900000,
  shutdownTimeoutMs: 25000,
}

export type RecoverySettings = typeof recoveryDefaults
export type UpdateSettings = typeof updateDefaults

export const diagnosticDefaults = {
  creepjsTimeoutMs: 120000,
  sannysoftTimeoutMs: 90000,
  httpTimeoutMs: 2000,
  demandRetentionMs: 3000,
}

export const httpStatusDefaults = {
  dnsTimeoutMs: 1000,
  readTimeoutMs: 2000,
  headersTimeoutMs: 5000,
  requestTimeoutMs: 5000,
  keepAliveTimeoutMs: 2000,
}

export const setupDefaults = { lockTimeoutMs: 10000, lockPollIntervalMs: 50, serviceWaitTimeoutMs: 120000 }
