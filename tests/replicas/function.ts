// No external imports, secrets or callbacks. The launcher hashes the bytes it copies.
const release = Deno.env.get("RELEASE")!
const member = Deno.env.get("MEMBER")!
Deno.serve((request) => {
  const path = new URL(request.url).pathname
  if (path.startsWith("/health/") && path !== "/health/" + release) {
    return new Response("wrong release", { status: 503 })
  }
  return Response.json({ member, release })
})
