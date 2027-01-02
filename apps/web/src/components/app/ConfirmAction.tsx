import { useState } from 'react'
import {
  AlertDialog, AlertDialogAction, AlertDialogCancel, AlertDialogContent,
  AlertDialogDescription, AlertDialogFooter, AlertDialogHeader, AlertDialogTitle,
} from '@/components/ui/alert-dialog'
import { Button } from '@/components/ui/button'

// Key the control by the reviewed target so a refresh cannot transfer approval.
export function ConfirmAction({ label, title, description, confirm, disabled, onConfirm, variant = 'outline' }: {
  label: string
  title: string
  description: string
  confirm: string
  disabled: boolean
  onConfirm: () => void
  variant?: 'outline' | 'ghost'
}) {
  const [open, setOpen] = useState(false)
  return <>
    <Button type="button" variant={variant} disabled={disabled} aria-haspopup="dialog" onClick={() => setOpen(true)}>
      {label}
    </Button>
    <AlertDialog open={open} onOpenChange={setOpen}>
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>{title}</AlertDialogTitle>
          <AlertDialogDescription>{description}</AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel>Cancel</AlertDialogCancel>
          <AlertDialogAction type="button" variant="destructive" disabled={disabled} onClick={() => {
            setOpen(false)
            if (!disabled) onConfirm()
          }}>{confirm}</AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  </>
}
