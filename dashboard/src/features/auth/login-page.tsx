"use client"

import Link from "next/link"
import { useForm } from "react-hook-form"
import { zodResolver } from "@hookform/resolvers/zod"
import { Loader2 } from "lucide-react"

import { Button } from "@/components/ui/button"
import { AuthInput } from "./auth-input"
import { AuthDivider, AuthShell } from "./auth-shell"
import { Form } from "@/components/ui/form"

import { useAuth } from "@/features/auth/use-auth"
import { loginSchema, type LoginValues } from "@/features/auth/auth-schemas"
import { Fragment, useLayoutEffect, useRef, useSyncExternalStore } from "react"
import { toast } from "sonner"
import { accountIntentIsCurrent, captureAccountIntent, accountView, initialAccountView, retryAccountLogout, subscribeAccount } from "./account-coordination"

export default function LoginPage({ reconnect = false }: { reconnect?: boolean }) {
  const mounted = useRef(false)
  useLayoutEffect(() => {
    mounted.current = true
    return () => { mounted.current = false }
  }, [])
  const account = useSyncExternalStore(subscribeAccount, accountView, initialAccountView)
  const { login, isLoginLoading: isLoading } = useAuth()

  const form = useForm<LoginValues>({
    resolver: zodResolver(loginSchema),
    defaultValues: {
      email: "",
      password: ""
    },
    mode: "onChange",
    reValidateMode: "onChange"
  })

  const onSubmit = (values: LoginValues) => {
    login({ email: values.email, password: values.password })
  }

  return (
    <AuthShell>
      <div className="flex flex-col items-center gap-7 text-center">
        <div className="space-y-2.5">
          <h1 className="text-[28px] font-semibold leading-tight tracking-tight">Welcome back</h1>
          <p className="text-sm leading-relaxed text-muted-foreground">{reconnect ? "Sign in again to verify your dashboard account." : "Enter your credentials to sign in to your account"}</p>
        </div>
        {reconnect && account.state === "locked" && account.retryLogout && (
          <Button type="button" variant="outline" size="lg" className="h-11 w-full rounded-full active:scale-[0.98]" onClick={() => {
            let token: string | undefined
            try { token = captureAccountIntent() } catch { return }
            void retryAccountLogout((startedToken) => { token = startedToken }).catch((error: unknown) => {
              if (error instanceof DOMException && error.name === "AbortError") return
              if (mounted.current && accountIntentIsCurrent(token)) toast.error("Could not confirm server sign-out. Reconnect to continue.")
            })
          }}>Retry sign-out</Button>
        )}
        <AuthDivider />
        <Form {...form}>
          <form method="post" onSubmit={form.handleSubmit(onSubmit)} className="flex w-full flex-col gap-4 text-left">
            <AuthInput name="email" label="Email" placeholder="Enter your email address" />

            <AuthInput name="password" label="Password" type="password" placeholder="••••••••" />

            <Button type="submit" size="lg" className="mt-1 h-11 w-full rounded-full active:scale-[0.98]" disabled={isLoading}>
              {isLoading ? (
                <Fragment>
                  <Loader2 className="mr-2 h-4 w-4 animate-spin" />
                  Signing in...
                </Fragment>
              ) : (
                "Sign in"
              )}
            </Button>
          </form>
        </Form>
        <div className="text-sm text-muted-foreground">
          Don&apos;t have an account?{" "}
          <Link href="/signup" className="font-medium text-primary hover:underline">
            Sign up
          </Link>
        </div>
      </div>
    </AuthShell>
  )
}
