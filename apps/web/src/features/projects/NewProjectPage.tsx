import { useClusterEdition, useHAPreflight } from '@/api/session'
import { zodResolver } from '@hookform/resolvers/zod'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ArrowLeft, ArrowRight, Database, Network, Rocket } from 'lucide-react'
import { useEffect, useRef, useState, type FormEvent } from 'react'
import { useForm } from 'react-hook-form'
import { Link, useNavigate, useSearchParams } from 'react-router-dom'
import { Alert } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Form } from '@/components/ui/form'
import { Spinner } from '@/components/ui/spinner'
import { PageHeader } from '@/components/app/PageHeader'
import { APIError, apiFetch } from '../../api/client'
import type { CreateProjectRequest, Project } from '../../api/types'
import { OperationPanel } from '../operations/OperationPanel'
import { channels, missingCredentials, SocialSetup, type SocialDraft } from '../authentication/SocialCredentials'
import { BasicStep } from './BasicStep'
import { ReviewStep } from './ReviewStep'
import { defaultConfiguration, normalizeCreateConfiguration, projectSchema, slugify, type ProjectForm } from './projectSchema'
import { ServiceConfiguration } from './wizard/ServiceConfiguration'
import { InfrastructureReviewStep, type InfrastructureSectionId } from './wizard/InfrastructureReviewStep'
import { SecurityIntegrationsStep } from './wizard/SecurityIntegrationsStep'
import { useProjectIdentityAvailability } from './wizard/useProjectIdentityAvailability'
import { WizardStepFrame, type WizardStepDirection } from './wizard/WizardStepFrame'
import { wizardSteps } from './wizard/types'

export function NewProjectPage() {
  const clusterEdition = useClusterEdition()
  const native = useHAPreflight()
  const [params] = useSearchParams()
  if (!native || params.get('mode') === 'single') return <SingleServerWizard clusterEdition={clusterEdition} />
  return <main className="page narrow-page space-y-6">
    <Link to="/projects" className="inline-flex items-center gap-2 text-muted-foreground"><ArrowLeft size={14} />Projects</Link>
    <PageHeader title="New project" description="Choose how to deploy this project." />
    <nav aria-label="Installation mode" className="grid gap-4 sm:grid-cols-2">
      <Link className="deployment-choice" to="/projects/new?mode=single">
        <Database /><strong>Single Server</strong>
        <p>Run Supabase on one server with Docker.</p>
      </Link>
      <Link className="deployment-choice" to="/ha/preflight">
        <Network /><strong>Native HA (Patroni)</strong>
        <p>Plan a three-node HA cluster (lab). Scaling is available with a configured controller.</p>
      </Link>
    </nav>
  </main>
}

function SingleServerWizard({ clusterEdition }: { clusterEdition: boolean }) {
  const [social, setSocial] = useState<SocialDraft>({})
  const [pendingChannel, setPendingChannel] = useState<string>()
  const [step, setStep] = useState(0); const [direction, setDirection] = useState<WizardStepDirection>('forward'); const [operation, setOperation] = useState<{ projectId: string; operationId: string }>(); const [openedInfrastructureSection, setOpenedInfrastructureSection] = useState<InfrastructureSectionId>(); const [tls, setTLS] = useState<{ enabled: boolean; certificate?: File; privateKey?: File }>({ enabled: false }); const navigate = useNavigate()
  const queryClient = useQueryClient()
  const wizardHeader = useRef<HTMLDivElement>(null)
  const previousStep = useRef(step)
  const form = useForm<ProjectForm, any, ProjectForm>({ resolver: zodResolver(projectSchema) as any, mode: 'onChange', defaultValues: { name: '', slug: '', preset: 'LIGHTWEIGHT', configuration: defaultConfiguration('LIGHTWEIGHT') as any } })
  const name = form.watch('name'); const values = form.watch()
  useEffect(() => { form.setValue('slug', slugify(name), { shouldValidate: form.formState.isSubmitted, shouldDirty: !!name }) }, [name, form])
  useEffect(() => {
    const heading = wizardHeader.current?.querySelector<HTMLHeadingElement>('h1')
    if (heading) heading.tabIndex = -1
    if (previousStep.current !== step) heading?.focus()
    previousStep.current = step
  }, [step])
  const showSocial = !clusterEdition && values.configuration.services.auth
  const selectedChannels = showSocial ? channels.filter(channel => social[channel.id]) : []
  const projects = useQuery({ queryKey: ['projects'], queryFn: () => apiFetch<{ projects: Project[] }>('/api/projects'), retry: false })
  const availability = useProjectIdentityAvailability(name, values.slug, projects.data?.projects, projects.error)
  const identityReady = availability.name.status === 'available' && availability.slug.status === 'available'
  const firstStepCanContinue = identityReady && form.formState.isValid
  const create = useMutation({
    mutationFn: (value: ProjectForm) => {
      // Leave placement absent for the original wizard and older Managers.
      const draft: CreateProjectRequest = {
        name: value.name, slug: value.slug, preset: value.preset,
        configuration: normalizeCreateConfiguration(value.configuration),
      }
      if (selectedChannels.length) draft.social = social
      if (value.deployment) draft.deployment = value.deployment
      let body: string | FormData = JSON.stringify(draft)
      if (tls.enabled) {
        if (!tls.certificate || !tls.privateKey) throw new Error('Upload both the certificate and its matching private key')
        const formData = new FormData()
        formData.set('draft', body)
        formData.set('certificate', tls.certificate)
        formData.set('privateKey', tls.privateKey)
        body = formData
      }
      return apiFetch<{ projectId: string; operationId: string }>('/api/projects', { method: 'POST', body })
    },
    onSuccess: result => {
      setPendingChannel(selectedChannels[0]?.id)
      setSocial({})
      setOperation(result)
    },
    onError: (error) => {
      if (error.message.startsWith('social.')) moveToStep(2)
      if (error instanceof APIError && error.status === 409) {
        form.setError('root.project', { message: error.message })
        queryClient.invalidateQueries({ queryKey: ['projects'] })
        moveToStep(0)
      }
    },
  })
  if (operation) return <main className="page narrow-page"><div className="page-heading"><PageHeader eyebrow="Installation in progress" title={`Installing ${values.name}`} description="You can leave this page. Progress is stored on the server." /></div><OperationPanel operationId={operation.operationId} projectId={operation.projectId} projectName={values.name} onSucceeded={(projectId) => navigate(pendingChannel ? `/projects/${projectId}/authentication/sign-in-providers?social=${pendingChannel}` : `/projects/${projectId}/overview`, { replace: true })} onDeleted={() => navigate('/projects', { replace: true })} /></main>
  const focusFirstInvalid = () => { window.setTimeout(() => document.querySelector<HTMLElement>('[aria-invalid="true"]')?.focus(), 0) }
  const revealInfrastructureSection = (section: InfrastructureSectionId, focusTrigger = false) => { setOpenedInfrastructureSection(section); window.setTimeout(() => { if (focusTrigger) document.querySelector<HTMLElement>(`[data-infrastructure-section="${section}"] [data-slot="collapsible-trigger"]`)?.focus(); setOpenedInfrastructureSection(undefined) }, 0) }
  const moveToStep = (nextStep: number) => {
    setDirection(nextStep < step ? 'backward' : 'forward')
    setStep(nextStep)
  }
  const socialComplete = () => {
    const missing = showSocial && missingCredentials(social)
    if (!missing) { form.clearErrors('root.social'); return true }
    form.setError('root.social', { message: `Complete the ${missing.name} credentials or turn off its configuration.` })
    moveToStep(2)
    return false
  }
  const validateAnd = async (target: number) => {
    if (step === 0) {
      const valid = await form.trigger(['name', 'slug', 'configuration.general.siteUrl', 'configuration.general.studioUsername', 'configuration.general.studioPassword'])
      if (valid && identityReady) moveToStep(target)
      else focusFirstInvalid()
      return
    }
    if (step === 2 && !socialComplete()) return
    if (await form.trigger()) moveToStep(target)
    else focusFirstInvalid()
  }
  const next = () => validateAnd(Math.min(wizardSteps.length - 1, step + 1))
  const install = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    if (!socialComplete()) return
    if (tls.enabled && (!tls.certificate || !tls.privateKey)) { form.setError('root.project', { message: 'Upload both the certificate and its matching private key' }); moveToStep(0); return }
    if (await form.trigger()) await form.handleSubmit((value) => create.mutate(value), () => undefined)(event)
    else await form.handleSubmit(() => undefined, (errors) => { const invalidStep = stepForError(errors); if (invalidStep === 3) revealInfrastructureSection(infrastructureSectionForError(errors)); moveToStep(invalidStep); focusFirstInvalid() })(event)
  }
  const currentStep = wizardSteps[step]
  return <main className="page narrow-page"><div className="page-heading" ref={wizardHeader}><PageHeader eyebrow="New runtime" title={step === wizardSteps.length - 1 ? 'Review installation' : 'Create a server'} description="Configure the complete Supabase runtime before Docker resources are created." actions={<span className="wizard-step">Step {step + 1} of {wizardSteps.length} · {currentStep.label}</span>} /></div>
  <Form {...form}><form className="wizard mt-3" onSubmit={install} noValidate><WizardStepFrame key={currentStep.id} step={currentStep.id} direction={direction}>{step === 0 && <BasicStep form={form} availability={availability} onRetryAvailability={() => { void projects.refetch() }} tls={tls} onTLSChange={setTLS} />}{step === 1 && <ServiceConfiguration form={form} />}{step === 2 && <>
    <SecurityIntegrationsStep form={form} />
    {showSocial && <SocialSetup draft={social} setDraft={setSocial} />}
  </>}{step === 3 && <div className="space-y-6">{selectedChannels.length > 0 && <section className="rounded-lg border border-border p-4 text-sm">
    <strong>Social login drafts · {selectedChannels.map(channel => channel.name).join(', ')}</strong>
    <p className="mt-1 text-muted-foreground">Login stays disabled until you register the callback URLs and enable each provider.</p>
    <Button type="button" variant="outline" className="mt-3" onClick={() => moveToStep(2)}>Edit social login</Button>
  </section>}<InfrastructureReviewStep form={form} openedSection={openedInfrastructureSection} /><ReviewStep project={values} onEdit={(target) => moveToStep(wizardSteps.findIndex((item) => item.id === target))} onEditInfrastructure={() => revealInfrastructureSection('database-realtime', true)} /></div>}</WizardStepFrame>{(form.formState.errors.root || create.error) && <Alert variant="destructive" className="mt-4">{String(form.formState.errors.root?.social?.message || form.formState.errors.root?.project?.message || form.formState.errors.root?.message || create.error?.message)}</Alert>}<div className="wizard-footer"><Button variant="secondary" nativeButton={false} render={<Link to="/projects" />}><ArrowLeft size={15} />Cancel</Button><div className="flex gap-2">{step > 0 && <Button variant="secondary" type="button" onClick={() => moveToStep(step - 1)}><ArrowLeft size={15} />Back</Button>}{step < wizardSteps.length - 1 && <Button type="button" disabled={step ===0 && !firstStepCanContinue} onClick={next}>Continue<ArrowRight size={15} /></Button>}{step === wizardSteps.length - 1 && <Button type="submit" disabled={create.isPending} aria-busy={create.isPending}>{create.isPending ? <Spinner data-icon="inline-start" aria-label="Creating operation" /> : <Rocket size={15} />}{create.isPending ? 'Creating operation…' : 'Install server'}</Button>}</div></div></form></Form></main>
}

function stepForError(errors: Record<string, unknown>): number {
  const path = errorPath(errors)
  if (/^(name|slug|configuration\.general)/.test(path)) return 0
  if (path.startsWith('configuration.auth') || path.startsWith('configuration.storage') || path.startsWith('configuration.functions')) return 2
  if (path.startsWith('configuration.database') || path.startsWith('configuration.realtime') || path.startsWith('configuration.pooler') || path.startsWith('configuration.network')) return 3
  return 1
}

function infrastructureSectionForError(errors: Record<string, unknown>): InfrastructureSectionId {
  const path = errorPath(errors)
  if (path.startsWith('configuration.pooler')) return 'pooler'
  if (path.startsWith('configuration.network')) return 'gateway-network'
  return 'database-realtime'
}

function errorPath(errors: Record<string, unknown>): string {
  const find = (value: unknown, path: string[] = []): string[] | undefined => {
    if (!value || typeof value !== 'object') return undefined
    for (const [key, child] of Object.entries(value)) {
      if (key === 'message' || key === 'type' || key === 'ref') continue
      const next = [...path, key]
      if (child && typeof child === 'object' && 'message' in child && typeof (child as { message?: unknown }).message === 'string') return next
      const nested = find(child, next)
      if (nested) return nested
    }
    return undefined
  }
  return find(errors)?.join('.') ?? ''
}
