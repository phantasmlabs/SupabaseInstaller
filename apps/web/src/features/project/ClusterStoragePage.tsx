import { useState } from 'react'
import { useParams } from 'react-router-dom'
import { useMutation, useQuery } from '@tanstack/react-query'
import { Download, Folder, Upload } from 'lucide-react'
import { apiFetch } from '@/api/client'
import { PageHeader } from '@/components/app/PageHeader'
import { Button } from '@/components/ui/button'
import { Card, CardContent } from '@/components/ui/card'
import { Input } from '@/components/ui/input'

type Item = { id: string; name: string }
const valid = /^[a-zA-Z0-9_][a-zA-Z0-9_. -]{0,190}$/

export function ClusterStoragePage() {
  const { projectId } = useParams()
  const url = '/api/projects/' + projectId + '/storage'
  const buckets = useQuery({queryKey: [url], queryFn: () => apiFetch<Item[]>(url), retry: false})
  const [selected, select] = useState('')
  const bucket = buckets.data?.find(b => b.id === selected) ?? buckets.data?.[0]
  return <main className="page space-y-5">
    <PageHeader title="Storage" description="Browse buckets and manage files at the bucket root." />
    {buckets.isPending && <p>Loading buckets…</p>}
    {buckets.isError && <p role="alert">{buckets.error.message}</p>}
    {buckets.data?.length === 0 && <p>No buckets found.</p>}
    <div className="flex flex-wrap gap-2">{buckets.data?.map(b =>
      <Button key={b.id} variant={b.id === bucket?.id ? 'default' : 'outline'} onClick={() => select(b.id)}><Folder />{b.name}</Button>)}</div>
    {bucket && <Files key={bucket.id} url={url + '/' + encodeURIComponent(bucket.id)} />}
  </main>
}

function Files({url}: {url:string}) {
  const [file, setFile] = useState<File>()
  const files = useQuery({queryKey: [url], queryFn: () => apiFetch<Item[]>(url), retry: false})
  const upload = useMutation({
    mutationFn: (item:File) => {
      const form = new FormData()
      form.append('file', item)
      return apiFetch(url + '/' + encodeURIComponent(item.name), {method:'POST',body:form})
    },
    onSuccess: () => { setFile(undefined); void files.refetch() },
  })
  const invalid = file && (!valid.test(file.name) || file.size > 50 * 1024 * 1024)
  return <Card><CardContent className="space-y-4">
    <div className="flex flex-wrap gap-2">
      <Input key={upload.isSuccess ? 'saved' : 'choose'} className="min-w-0 flex-1" type="file" aria-label="Choose file" disabled={upload.isPending}
        onChange={e => { setFile(e.target.files?.[0]); if (upload.isError) upload.reset() }} />
      <Button disabled={!file || invalid || upload.isPending} onClick={() => file && upload.mutate(file)}><Upload />{upload.isPending ? 'Uploading…' : 'Upload'}</Button>
    </div>
    {invalid && <p role="alert">Use a file up to 50 MiB with a simple English name, numbers, spaces, dots, underscores or hyphens.</p>}
    {upload.isError && <p role="alert">{upload.error.message}</p>}
    {upload.isSuccess && !file && <p role="status">File uploaded.</p>}
    {files.isPending && <p>Loading files…</p>}
    {files.isError && <p role="alert">{files.error.message}</p>}
    {files.data?.length === 0 && <p>No files yet.</p>}
    {files.data?.map(f => <div className="flex items-center justify-between gap-3 border-t pt-3" key={f.name}>
      <span className="break-all">{f.name}</span>
      {f.id && valid.test(f.name) ? <a className="flex items-center gap-2 text-primary" download={f.name} href={url + '/' + encodeURIComponent(f.name)}><Download size={15}/>Download</a> : <span>{f.id ? 'Use Storage API' : 'Folder'}</span>}
    </div>)}
    {files.data?.length === 100 && <p>Showing the first 100 entries.</p>}
  </CardContent></Card>
}
