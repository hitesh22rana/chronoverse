"use client"

import Link from "next/link"
import { useForm } from "react-hook-form"
import { zodResolver } from "@hookform/resolvers/zod"
import { Loader2 } from "lucide-react"

import { Button } from "@/components/ui/button"
import { AuthInput } from "./auth-input"
import {
  Card,
  CardContent,
  CardDescription,
  CardFooter,
  CardHeader,
  CardTitle
} from "@/components/ui/card"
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
    <div className="flex min-h-screen items-center justify-center px-4 py-12 sm:px-6 lg:px-8">
      <Card className="w-full max-w-md">
        <CardHeader className="space-y-1 text-center">
          <CardTitle className="text-3xl font-bold">Welcome back</CardTitle>
          <CardDescription>{reconnect ? "Sign in again to verify your dashboard account." : "Enter your credentials to sign in to your account"}</CardDescription>
        </CardHeader>
        <CardContent>
          {reconnect && account.state === "locked" && account.retryLogout && (
            <Button type="button" variant="outline" className="mb-4" onClick={() => {
              let token: string | undefined
              try { token = captureAccountIntent() } catch { return }
              void retryAccountLogout((startedToken) => { token = startedToken }).catch((error: unknown) => {
                if (error instanceof DOMException && error.name === "AbortError") return
                if (mounted.current && accountIntentIsCurrent(token)) toast.error("Could not confirm server sign-out. Reconnect to continue.")
              })
            }}>Retry sign-out</Button>
          )}
          <Form {...form}>
            <form method="post" onSubmit={form.handleSubmit(onSubmit)} className="space-y-4">
              <AuthInput name="email" label="Email" placeholder="Enter your email address" />

              <AuthInput name="password" label="Password" type="password" placeholder="••••••••" />

              <Button type="submit" className="w-full" disabled={isLoading}>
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
        </CardContent>
        <CardFooter className="flex justify-center">
          <div className="text-sm text-muted-foreground">
            Don&apos;t have an account?{" "}
            <Link href="/signup" className="font-medium text-primary hover:underline">
              Sign up
            </Link>
          </div>
        </CardFooter>
      </Card>
    </div>
  )
}
