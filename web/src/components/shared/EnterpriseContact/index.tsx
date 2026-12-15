import { useState, type ReactNode } from "react";
import { useMutation } from "@tanstack/react-query";
import { CircleCheck } from "lucide-react";

import { ActionError } from "@/components/shared/ActionError";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Textarea } from "@/components/ui/textarea";
import { SUPPORT_EMAIL } from "@/lib/contact";
import { INQUIRY_LIMITS, submitEnterpriseInquiryMutationOptions } from "@/lib/queries/enterprise";

export function EnterpriseContact() {
  const [open, setOpen] = useState(false);

  return (
    <>
      <Button
        type="button"
        variant="secondary"
        size="lg"
        className="shrink-0 max-sm:w-full [@media(pointer:coarse)]:min-h-11"
        onClick={() => setOpen(true)}
      >
        Contact us
      </Button>
      {open ? <ContactDialog onClose={() => setOpen(false)} /> : null}
    </>
  );
}

function ContactDialog({ onClose }: { onClose: () => void }) {
  const send = useMutation(submitEnterpriseInquiryMutationOptions());

  return (
    <Dialog open onOpenChange={(next) => (next || send.isPending ? undefined : onClose())}>
      <DialogContent className="max-h-[calc(100svh-2rem)] overflow-y-auto sm:max-w-lg">
        {send.isSuccess ? (
          <div className="flex flex-col items-start gap-4">
            <CircleCheck className="size-6 text-positive" aria-hidden="true" />
            <DialogHeader className="text-left">
              <DialogTitle>Message sent</DialogTitle>
              <DialogDescription>We&apos;ll reply to {send.variables.email}.</DialogDescription>
            </DialogHeader>
            <Button type="button" size="sm" onClick={onClose} autoFocus>
              Done
            </Button>
          </div>
        ) : (
          <>
            <DialogHeader className="text-left">
              <DialogTitle>Contact us about Enterprise</DialogTitle>
              <DialogDescription>
                Tell us what you run and we&apos;ll reply by email.
              </DialogDescription>
            </DialogHeader>
            <form
              className="flex flex-col gap-4"
              onSubmit={(event) => {
                event.preventDefault();
                const form = new FormData(event.currentTarget);
                const field = (name: string) => String(form.get(name)).trim();
                send.mutate({
                  name: field("name"),
                  email: field("email"),
                  company: field("company"),
                  message: field("message"),
                });
              }}
            >
              <fieldset className="flex min-w-0 flex-col gap-4" disabled={send.isPending}>
                <div className="grid gap-4 sm:grid-cols-2">
                  <Field label="Name">
                    <Input
                      autoFocus
                      required
                      name="name"
                      autoComplete="name"
                      maxLength={INQUIRY_LIMITS.name}
                    />
                  </Field>
                  <Field label="Company">
                    <Input
                      required
                      name="company"
                      autoComplete="organization"
                      maxLength={INQUIRY_LIMITS.company}
                    />
                  </Field>
                </div>
                <Field label="Work email">
                  <Input
                    required
                    type="email"
                    name="email"
                    autoComplete="email"
                    maxLength={INQUIRY_LIMITS.email}
                  />
                </Field>
                <Field label="What do you need?">
                  <Textarea
                    required
                    name="message"
                    rows={5}
                    maxLength={INQUIRY_LIMITS.message}
                    placeholder="Workloads, GPU models, containers at once, regions"
                    className="resize-y leading-relaxed"
                  />
                </Field>
              </fieldset>
              {send.error ? (
                <div className="grid gap-1 text-xs text-muted-foreground">
                  <ActionError error={send.error} />
                  <p>
                    You can also write to{" "}
                    <a
                      className="interactive-link text-foreground underline underline-offset-4"
                      href={`mailto:${SUPPORT_EMAIL}`}
                    >
                      {SUPPORT_EMAIL}
                    </a>
                    .
                  </p>
                </div>
              ) : null}
              <div className="flex justify-end gap-2">
                <Button
                  type="button"
                  size="sm"
                  variant="ghost"
                  disabled={send.isPending}
                  onClick={onClose}
                >
                  Cancel
                </Button>
                <Button type="submit" size="sm" pending={send.isPending}>
                  Send message
                </Button>
              </div>
            </form>
          </>
        )}
      </DialogContent>
    </Dialog>
  );
}

function Field({ label, children }: { label: string; children: ReactNode }) {
  return (
    <label className="grid gap-1.5 text-xs text-muted-foreground">
      {label}
      {children}
    </label>
  );
}
