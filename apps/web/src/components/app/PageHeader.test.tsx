import { render, screen } from "@testing-library/react"

import { Button } from "@/components/ui/button"

import { PageHeader } from "./PageHeader"

it("renders a semantic page title with its action slot", () => {
  render(
    <PageHeader
      eyebrow="Projects"
      title="Create a project"
      description="Choose the infrastructure for your new project."
      actions={
        <>
          <Button>Save draft</Button>
          <Button variant="outline">Cancel</Button>
        </>
      }
    />,
  )

  const header = screen.getByRole("banner")

  expect(header).toBeInTheDocument()
  expect(header).toHaveAttribute("data-density", "dashboard")
  expect(header).toHaveClass("dashboard-page-header")
  expect(header).toHaveClass(
    "w-full",
    "max-[560px]:flex-col",
    "max-[560px]:items-start",
  )
  expect(
    screen.getByRole("heading", { level: 1, name: "Create a project" }),
  ).toBeInTheDocument()
  expect(screen.getByText("Projects")).toBeInTheDocument()
  expect(
    screen.getByText("Choose the infrastructure for your new project."),
  ).toBeInTheDocument()
  const saveDraft = screen.getByRole("button", { name: "Save draft" })
  const actions = saveDraft.closest('[data-slot="page-header-actions"]')

  expect(saveDraft).toBeInTheDocument()
  expect(screen.getByRole("button", { name: "Cancel" })).toBeInTheDocument()
  expect(actions).toHaveClass("flex", "shrink-0", "items-center", "gap-2")
})

it.each([0, 1, 3])('retains the narrow page layout with %s header actions', (count) => {
  render(<PageHeader title="Server details" description="An optional description"
    actions={count ? Array.from({ length: count }, (_, index) => <Button key={index}>Action {index}</Button>) : undefined}
  />)
  const header = screen.getByRole('banner')
  const actions = header.querySelector('[data-slot="page-header-actions"]')
  expect(header).toHaveClass('w-full', 'max-[560px]:flex-col', 'max-[560px]:items-start')
  expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('Server details')
  expect(header.querySelectorAll('button')).toHaveLength(count)
  if (count) expect(actions).toHaveClass('shrink-0', 'items-center', 'gap-2')
  else expect(actions).toBeNull()
})
