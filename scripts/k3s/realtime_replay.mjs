// Pass the user's authenticated Supabase client. Store the event id, cursor
// and business effect atomically in commit(). The lock is local to this
// subscription, so commit() must also enforce its expected cursor across tabs.
export function recipientReplay({ client, project, recipient, load, commit }) {
  if (!project || !recipient || typeof load !== 'function' || typeof commit !== 'function') {
    throw new Error('An authenticated project, recipient and durable cursor store are required')
  }
  const key = JSON.stringify([project,recipient])
  let running, again = false, closed = false
  const pull = async () => {
    let prior = await load(key) ?? { cursor: '0', eventId: null }
    do {
      again = false
      if (closed) return
      const {data, error} = await client.rpc('sbi_read_events', {
        p_recipient: recipient, p_after: prior.cursor, p_previous: prior.eventId, p_limit: 100,
      })
      if (error) throw error
      if (closed) return
      if (!Array.isArray(data) || data.length > 100) throw new Error('Invalid replay response')
      for (const event of data) {
        if (closed) return
        if (!event.event_id || event.cursor_value !== (BigInt(prior.cursor) + 1n).toString()) {
          throw new Error('Event history is discontinuous')
        }
        const next = { cursor: event.cursor_value, eventId: event.event_id }
        if (await commit({key, prior, event, next}) !== true) throw new Error('Event commit was not confirmed')
        prior = next
      }
      again ||= data.length === 100
    } while (again)
    return prior
  }
  function sync() {
    if (closed) return Promise.reject(new Error('Replay closed'))
    if (running) { again = true; return running }
    running = pull().finally(() => { running = undefined })
    return running
  }
  // Subscribe before the first sync. Trigger sync again on every SUBSCRIBED
  // transition, every notification and a periodic application refresh. Never
  // treat a Broadcast payload as proof that an order or asset was committed.
  return { sync, close() { closed = true; return running } }
}
