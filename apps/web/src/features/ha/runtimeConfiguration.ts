import { queryOptions } from '@tanstack/react-query'
import { apiFetch } from '@/api/client'
import type { DatabaseConfig, AuthConfig, FunctionsConfig, GeneralConfig, StorageConfig } from '@/api/types'
import type { ConfigurationSnapshot, PendingConfigurationSave } from '../project/configuration/types'

type Runtime = { revision: number; applied: number; values: Record<string,string>; secrets: string[] }
const endpoint = (id:string) => '/api/projects/'+id+'/runtime-settings'

export function configurationOptions(id: string) {
  return queryOptions<ConfigurationSnapshot>({
    queryKey: ['project-configuration', id],
    queryFn: () => readConfiguration(id),
    enabled: !!id,
    ...(id.startsWith('ha.k3s-') && {
      // A rejected live inspection is expensive. Let maintenance polling or
      // an explicit retry handle it instead of immediately queuing a second one.
      retry: false,
      // Only reuse the redacted, applied read-only view across nearby visits.
      // Access grants and previews are separate queries. Writes invalidate this one.
      staleTime: query => {
        const data = query.state.data
        return !query.state.error && data?.readOnlyValues && data.revision === data.lastGoodRevision
          ? 30_000 : 5_000
      },
    }),
  })
}

export async function readConfiguration(id:string): Promise<ConfigurationSnapshot> {
  if (!id.startsWith('ha.k3s-')) return apiFetch('/api/projects/'+id+'/configuration')
  // The Studio link also observes this query. Keep the wizard schemas out
  // of the dashboard shell until a cluster actually requests configuration.
  const [runtime, { defaultConfiguration }] = await Promise.all([
    apiFetch<Runtime>(endpoint(id)), import('../projects/projectSchema'),
  ])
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

export async function saveRuntime(id:string,revision:number,pending:PendingConfigurationSave) {
  const changes = new Map<string,string>()
  const unsupported = () => { throw new Error('This setting is managed by the cluster. No changes were sent.') }
  const auth = pending.value as AuthConfig
  const general = pending.value as GeneralConfig
  if (pending.section==='storage') {
    const storage = pending.value as StorageConfig
    changes.set('fileLimit',String(storage.uploadFileSizeLimit/1048576))
    changes.set('objectStore',JSON.stringify(storage))
  } else if (pending.section==='services') {
    for (const key of ['gateway','auth','rest','functions','storage','realtime','supavisor','studio','postgresMeta','imgproxy','directDb','logs','vector']) changes.set('services.'+key,String(Reflect.get(pending.value as object,key)))
  } else if (pending.section === 'functions') {
    const functions = pending.value as FunctionsConfig
    for (const key of ['workerTimeoutMs','memoryLimitMb'] as const) {
      if (pending.labels.includes(key)) changes.set(key,String(functions[key] ?? ''))
    }
    if (pending.labels.includes('defaultJwtVerification')) changes.set('verifyJWT',String(functions.defaultJwtVerification))
    for (const {name,value} of functions.variables) {
      if (value.action==='replace') {
        if (!value.value) throw new Error('Enter a non-empty secret value.')
        changes.set('secret:'+name,value.value)
      } else if (value.action==='remove') changes.set('secret:'+name,'')
    }
  } else if (pending.section==='captcha') {
    changes.set('captcha', JSON.stringify(pending.value))
  } else if (pending.section==='smtp' || pending.section==='oauth') {
    changes.set(pending.section==='smtp' ? 'smtp' : 'oauth.'+pending.provider,JSON.stringify(pending.value))
  } else for (const label of pending.labels) {
    const field = label.replaceAll(' → ','.')
    if (pending.section==='database' && (field==='capacity' || field.startsWith('capacity.') || field.startsWith('Project capacity.'))) {
      const cap=(pending.value as DatabaseConfig).capacity
      changes.set('database.capacity',cap ? JSON.stringify(cap) : '')
      continue
    }
    switch (pending.section+'.'+field) {
      case 'auth.disableSignup':
      case 'auth.email.allowSignup': changes.set('signup',String(auth.email.allowSignup)); break
      case 'auth.email.doubleConfirmChanges':
      case 'auth.email.secureEmailChange': changes.set('email.secureEmailChange',String(auth.email.secureEmailChange)); break
      case 'auth.email.confirmEmail': changes.set('emailConfirm',String(auth.email.confirmEmail)); break
      case 'auth.rateLimits.emailSent': changes.set('emailRate',String(auth.rateLimits.emailSent)); break
      case 'auth.mfa.totpEnrollEnabled': changes.set('totp',String(auth.mfa.totpEnrollEnabled)); break
      case 'auth.redirectUrls': changes.set('redirect',auth.redirectUrls.join(',')); break
      case 'network.gateway': changes.set('network.gateway',String(Reflect.get(pending.value as object,'gateway'))); break
      case 'general.authSiteUrl': changes.set('site',general.authSiteUrl || general.siteUrl); break
      case 'general.siteUrl': changes.set('publicBase',general.siteUrl); break
      case 'pooler.poolSize':
      case 'pooler.maxClientConnections':
      case 'pooler.internalDbPoolSize':
      case 'realtime.maxConnections':
      case 'realtime.databasePoolSize':
      case 'realtime.logLevel':changes.set(pending.section+'.'+field,String(Reflect.get(pending.value as object,field)));break
      case 'database.maxConnections':
      case 'database.sharedBuffers':changes.set('database.'+field,String(Reflect.get(pending.value as object,field)));break
      default: {
        if (pending.section!=='auth') unsupported()
        if (field.startsWith('mailer.') && auth.mailer) {
          const [,part,name]=field.split('.')
          if (part==='templates' || part==='notifications') {
            changes.set('mailer.'+part+'.'+name,JSON.stringify(Reflect.get(auth.mailer[part],name)))
            break
          }
        }
        if (field.startsWith('phone.')) {
          changes.set('phone',JSON.stringify(auth.phone))
          break
        }
        const [group,key]=field.split('.')
        const value = group==='email' || group==='mfa' || group==='rateLimits'
          ? Reflect.get(auth[group],key) : Reflect.get(auth,field)
        if (!['boolean','number','string'].includes(typeof value)) unsupported()
        changes.set(field,String(value))
      }
    }
  }
  if (!changes.size) unsupported()
  return applyRuntimeBatch(id, revision, changes)
}

export async function applyRuntimeBatch(id:string, revision:number, changes:Map<string,string>) {
    const key = 'batch'
    const value = JSON.stringify(Object.fromEntries(changes))
    let result = await apiFetch<Runtime>(endpoint(id),{method:'PUT',body:JSON.stringify({key,value,revision})})
    revision++
    for (let attempt=0;result.applied<revision;attempt++) {
      if (attempt>=45) throw new Error('Rollout is still pending. Refresh to check the applied revision.')
      await new Promise(resolve=>setTimeout(resolve,2000))
      result = await apiFetch<Runtime>(endpoint(id))
    }
    if (result.revision!==revision) throw new Error('Configuration changed. Reload before saving again.')
  return {projectId:id,operationId:'',revision}
}
