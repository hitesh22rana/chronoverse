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
import { signupSchema, type SignupValues } from "@/features/auth/auth-schemas"
import { Fragment } from "react"

export default function SignupPage() {
  const { signup, isSignupLoading: isLoading } = useAuth()

  const form = useForm<SignupValues>({
    resolver: zodResolver(signupSchema),
    defaultValues: {
      email: "",
      password: "",
      confirmPassword: ""
    },
    mode: "onChange",
    reValidateMode: "onChange"
  })

  const onSubmit = (values: SignupValues) => {
    signup({ email: values.email, password: values.password })
  }

  return (
    <AuthShell>
      <div className="flex flex-col items-center gap-7 text-center">
        <div className="space-y-2.5">
          <h1 className="text-[28px] font-semibold leading-tight tracking-tight">Create an account</h1>
          <p className="text-sm leading-relaxed text-muted-foreground">Enter your information to create your account</p>
        </div>
        <AuthDivider />
        <Form {...form}>
          <form method="post" onSubmit={form.handleSubmit(onSubmit)} className="flex w-full flex-col gap-4 text-left">
            <AuthInput name="email" label="Email" placeholder="Enter your email address" />

            <AuthInput name="password" label="Password" type="password" placeholder="Create a password" />

            <AuthInput name="confirmPassword" label="Confirm Password" type="password" placeholder="Confirm your password" />

            <Button type="submit" size="lg" className="mt-1 h-11 w-full rounded-full active:scale-[0.98]" disabled={isLoading}>
              {isLoading ? (
                <Fragment>
                  <Loader2 className="mr-2 h-4 w-4 animate-spin" />
                  Creating account...
                </Fragment>
              ) : (
                "Create account"
              )}
            </Button>
          </form>
        </Form>
        <div className="text-sm text-muted-foreground">
          Already have an account?{" "}
          <Link href="/login" className="font-medium text-primary hover:underline">
            Sign in
          </Link>
        </div>
      </div>
    </AuthShell>
  )
}
