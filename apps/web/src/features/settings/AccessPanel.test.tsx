import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { AccessPanel } from './AccessPanel'

it('requires a personal password for an invited viewer and displays the rescue code only after verification',async()=>{
  const user=userEvent.setup()
  const send=vi.fn()
    .mockResolvedValueOnce(new Response(JSON.stringify({value:'test-setup-key'})))
    .mockResolvedValueOnce(new Response(JSON.stringify({value:'one-use-recovery'})))
  vi.stubGlobal('fetch',send)
  render(<QueryClientProvider client={new QueryClient()}><AccessPanel account={{role:'viewer',username:'alice'}}/></QueryClientProvider>)
  await user.type(screen.getByLabelText('Your current password'),'initial passphrase')
  await user.click(screen.getByText('Get setup key'))
  expect(await screen.findByText('test-setup-key')).toBeInTheDocument()
  expect(screen.queryByText('Create member')).toBeNull()
  await user.type(screen.getByLabelText('Your current password'),'initial passphrase')
  await user.type(screen.getByLabelText('Choose your own new password'),'personal passphrase')
  await user.type(screen.getByLabelText('Fresh authenticator code'),'123456')
  await user.click(screen.getByText('Verify and enable MFA'))
  expect(await screen.findByText('one-use-recovery')).toBeInTheDocument()
  expect(screen.queryByText('test-setup-key')).toBeNull()
  expect(JSON.parse(send.mock.calls[1][1].body)).toEqual({action:'confirm',password:'initial passphrase',newPassword:'personal passphrase',code:'123456'})
})
