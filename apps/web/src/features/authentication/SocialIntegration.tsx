/// <reference types="vite/client" />
import { CopyButton } from '@/components/app/CopyButton'
import type { Channel } from './SocialCredentials'
import template from './social-login.mjs?raw'

export function SocialIntegration({ channel, projectUrl }: { channel: Channel; projectUrl?: string }) {
  const valid = projectUrl && URL.canParse(projectUrl) && projectUrl.startsWith('https://') &&
    new URL(projectUrl).origin === projectUrl
  const origin = valid ? projectUrl : 'https://api.example.com'
  const code = template.replace("'https://api.example.com'", JSON.stringify(origin))
    .replace('custom:wechat', 'custom:' + channel.id)
  return <details className="min-w-0 rounded-lg border border-border p-4 text-sm">
    <summary className="cursor-pointer font-medium">Connect {channel.name} to your web app</summary>
    <div className="mt-3 grid min-w-0 gap-3">
      <p>Allow your app’s exact <code>/auth/callback</code> URL in Supabase Redirect URLs. Register the gateway callback shown above with {channel.name}.</p>
      {!valid && <p>Replace the example API origin with your Supabase project URL before use.</p>}
      <p>Save this module as <code>social-login.mjs</code>. Pass <code>createClient</code> from @supabase/supabase-js and your project’s publishable or anon key to <code>createSocialLogin</code>. Never use a service role key.</p>
      <div className="flex items-center justify-between">
        <span>JavaScript · PKCE · custom:{channel.id}</span>
        <CopyButton value={code} label={channel.name + ' login module'} />
      </div>
      <pre className="max-h-64 overflow-auto rounded-md bg-muted p-3 text-xs"><code>{code}</code></pre>
      <p>Call <code>start()</code> from your sign-in button and <code>complete()</code> on the callback page in the same browser and origin. Handle errors before navigating away.</p>
      <p>After sign-in, read <code>session.user.user_metadata.nickname</code> and <code>session.user.user_metadata.avatar_url</code> from the session returned by <code>complete()</code>. These fields depend on {channel.name} permissions and may be missing. For a linked account, read the matching <code>custom:{channel.id}</code> identity’s <code>identity_data</code> from <code>getUser()</code>.</p>
      <p>To link an account, enable manual linking and allow <code>/auth/link/callback</code> on the same origin. Call <code>link()</code> while signed in, then <code>complete()</code> on that callback. If you receive <code>identity_already_exists</code>, keep both accounts separate.</p>
      <p>After the user confirms, pass the selected identity’s <code>identity_id</code> to <code>unlink()</code>. Keep another working sign-in method.</p>
    </div>
  </details>
}
