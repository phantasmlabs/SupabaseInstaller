import { apiFetch } from '@/api/client'
import type { DatabaseConfig, AuthConfig, FunctionsConfig, GeneralConfig, StorageConfig } from '@/api/types'
import { defaultConfiguration } from '../projects/projectSchema'
import type { ConfigurationSnapshot, PendingConfigurationSave } from '../project/configuration/types'

type Runtime = { revision: number; applied: number; values: Record<string,string>; secrets: string[] }
const endpoint = (id:string) => '/api/projects/'+id+'/runtime-settings'

export async function readConfiguration(id:string): Promise<ConfigurationSnapshot & {projectUrl?:string}> {
  if (!id.startsWith('ha.k3s-')) return apiFetch('/api/projects/'+id+'/configuration')
  const runtime = await apiFetch<Runtime>(endpoint(id))
  const v = runtime.values
  const config = defaultConfiguration()
  config.revision = runtime.revision
  for (const name of Object.keys(config.services) as (keyof typeof config.services)[]) {
    config.services[name] = name === 'database' || (v['services.'+name] ?? (['gateway','auth','rest','functions','storage','realtime','supavisor'].includes(name) ? 'true' : 'false')) === 'true'
  }
  config.general.siteUrl = v.publicBase || v.apiOrigin || v.site
  config.general.authSiteUrl = v.site
  config.general.domain = new URL(v.apiOrigin || v.site).host
  for (const [path, raw] of Object.entries(v)) {
    const [group,field] = path.split('.')
    if (group==='mailer' && (field==='templates' || field==='notifications') && config.auth.mailer) {
      const name=path.split('.')[2]
      if (Object.prototype.hasOwnProperty.call(config.auth.mailer[field],name)) Reflect.set(config.auth.mailer[field],name,JSON.parse(raw))
    } else if (group === 'smtp' || group === 'phone' || group === 'captcha') config.auth[group] = JSON.parse(raw)
    else if (group === 'oauth' && field && field !== '__proto__') config.auth.oauth[field] = JSON.parse(raw)
    else {
      const target = group === 'email' || group === 'mfa' || group === 'rateLimits' ? config.auth[group] : config.auth
      const key = field ?? group
      if (!Object.prototype.hasOwnProperty.call(target,key)) continue
      const current = Reflect.get(target,key)
      if (typeof current==='boolean') Reflect.set(target,key,raw==='true')
      else if (typeof current==='number') Reflect.set(target,key,Number(raw))
      else if (typeof current==='string') Reflect.set(target,key,raw)
    }
  }
  for (const key of ['workerTimeoutMs','memoryLimitMb'] as const) {
    if (v[key]) config.functions[key] = Number(v[key])
  }
  config.functions.defaultJwtVerification = v.verifyJWT !== 'false'
  config.auth.enabled = config.services.auth
  config.auth.email.doubleConfirmChanges = config.auth.email.secureEmailChange
  config.auth.disableSignup = v.signup !== 'true'
  config.auth.email.allowSignup = !config.auth.disableSignup
  config.auth.email.confirmEmail = v.emailConfirm === 'true'
  config.auth.rateLimits.emailSent = Number(v.emailRate)
  config.auth.mfa.totpEnrollEnabled = v.totp === 'true'
  config.auth.redirectUrls = v.redirect ? v.redirect.split(',') : []
  config.realtime={maxConnections:Number(v['realtime.maxConnections']),databasePoolSize:Number(v['realtime.databasePoolSize']),logLevel:v['realtime.logLevel'] as typeof config.realtime.logLevel}
  config.pooler={transactionPort:Number(v['pooler.transactionPort'] ?? 18543),sessionPort:Number(v['pooler.sessionPort'] ?? 18432),poolSize:Number(v['pooler.poolSize']),maxClientConnections:Number(v['pooler.maxClientConnections']),internalDbPoolSize:Number(v['pooler.internalDbPoolSize'])}
  if (v['database.capacity']) config.database.capacity=JSON.parse(v['database.capacity'])
  config.database.maxConnections=Number(v['database.maxConnections'])
  config.database.sharedBuffers=v['database.sharedBuffers']
  config.storage.uploadFileSizeLimit = Number(v.fileLimit)*1048576
  config.network.gateway = v['network.gateway']==='nginx' ? 'nginx' : v['network.gateway']==='kong' ? 'kong' : 'envoy'
  config.network.apiPort = Number(v['network.apiPort'] ?? 18089)
  config.network.poolerPort = Number(v['network.poolerPort'] ?? (config.services.supavisor ? 18432 : 0))
  config.network.directDatabasePort = Number(v['network.directDatabasePort'] ?? (config.services.directDb ? 18433 : 0))
  config.network.httpsMode = 'external'
  if (v.tlsName) config.network.managedTls = {certificateName:v.tlsName,certificateFile:'/etc/nginx/ssl/project.pem',privateKeyFile:'/etc/nginx/ssl/project.key'}
  config.storage.s3CompatibleApi = false
  if (v.storage) Object.assign(config.storage, JSON.parse(v.storage))
  config.storage.localPath = '/var/lib/storage'
  config.functions.variables = runtime.secrets.map(name=>({name,valueSet:true,value:{action:''}}))
  return {projectId:id, readOnlyValues:v.configurationReadOnly === 'true' ? v : undefined,
    workerLimitsEnabled:v.workerLimitsEnabled==='true', projectUrl:v.apiOrigin || v.site, revision:runtime.revision,lastGoodRevision:runtime.applied,configuration:config as ConfigurationSnapshot['configuration']}
}
