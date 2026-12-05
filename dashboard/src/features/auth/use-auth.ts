"use client"

import { useLayoutEffect, useRef } from "react"
import { useRouter } from "next/navigation"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"

import { createIdempotencyKey, fetchApi } from "@/lib/api/client"
import { apiEndpoints } from "@/lib/api/endpoints"
import { accountCommand, accountCoordinationEnabled, accountIntentIsCurrent, accountIsCurrent, accountView, captureAccountIntent } from "./account-coordination"
import { notificationStore } from "@/features/notifications/notification-reconciliation"
import { resetWorkflowSession } from "@/features/workflows/workflow-freshness"
import {
  fingerprintSignupCredentials,
  selectSignupAttempt,
  type SignupAttempt,
} from "@/features/auth/signup-idempotency"

type LoginCredentials = {
    email: string
    password: string
}

type SignupCredentials = {
    email: string
    password: string
}

type AuthIntent = { expected?: string; current: () => boolean; started: (_token: string) => void; eligible: () => boolean }
type SignupCommand = SignupCredentials & { idempotencyKey: string; intent: AuthIntent }

function logoutRejectedBeforeHandler(error: Error | null) {
  const status = (error as (Error & { status?: number }) | null)?.status
  // CSRF middleware and ingress can reject before logout expires the cookies.
  return status === 400 || status === 403 || status === 429
}

export function useAuth() {
  const router = useRouter()
  const queryClient = useQueryClient()
  const signupAttemptRef = useRef<SignupAttempt | null>(null)

  const account = accountView().account
  const attempt = useRef(0)
  const mounted = useRef(true)
  useLayoutEffect(() => {
    mounted.current = true
    return () => { mounted.current = false }
  }, [])
  function captureIntent(protectedLogout: boolean): AuthIntent {
    const id = ++attempt.current
    const expected = accountCoordinationEnabled() ? captureAccountIntent() : undefined
    let token = expected
    const current = () => attempt.current === id && (protectedLogout || mounted.current)
    return { expected, current, started: (startedToken) => { token = startedToken }, eligible: () => current() && accountIntentIsCurrent(token) }
  }

  function prepareIntent(protectedLogout = false): AuthIntent | undefined {
    try { return captureIntent(protectedLogout) } catch (error) {
      toast.error(error instanceof Error ? error.message : "Dashboard account coordination is unavailable.")
    }
  }

  function clearSessionState() {
    notificationStore(queryClient).reset()
    resetWorkflowSession(queryClient)
    queryClient.clear()
  }

  const loginMutation = useMutation({
    networkMode: "always",
    mutationFn: async ({ credentials, intent }: { credentials: LoginCredentials; intent: AuthIntent }) => {
      if (accountCoordinationEnabled()) {
        return accountCommand("login", intent.expected, { email: credentials.email, body: JSON.stringify(credentials) }, intent.current, intent.started)
      }
      await fetchApi(apiEndpoints.auth.login, "failed to login", {
        method: "POST",
        body: JSON.stringify({ email: credentials.email, password: credentials.password }),
      })
    },
    onSuccess: (_, { intent }) => {
      if (!intent.eligible()) return
      clearSessionState()
      router.push("/")
    },
    onError: (error: Error, { intent }) => {
      if (intent.eligible()) toast.error(error.message)
    },
  })

  const signupMutation = useMutation({
    networkMode: "always",
    mutationFn: async (command: SignupCommand) => {
      if (accountCoordinationEnabled()) {
        return accountCommand("signup", command.intent.expected, {
          email: command.email,
          headers: { "Idempotency-Key": command.idempotencyKey },
          body: JSON.stringify({ email: command.email, password: command.password }),
        }, command.intent.current, command.intent.started)
      }
      await fetchApi(apiEndpoints.auth.signup, "failed to signup", {
        method: "POST",
        headers: { "Idempotency-Key": command.idempotencyKey },
        body: JSON.stringify({ email: command.email, password: command.password }),
      })
    },
    onSuccess: (_, command) => {
      if (!command.intent.eligible()) return
      signupAttemptRef.current = null
      clearSessionState()
      router.push("/")
    },
    onError: (error: Error, command) => {
      if (command.intent.eligible()) toast.error(error.message)
    },
  })

  const logoutMutation = useMutation({
    networkMode: "always",
    mutationFn: async (intent: AuthIntent & { startingPath: string }) => {
      if (accountCoordinationEnabled()) {
        return accountCommand("logout", intent.expected, {}, intent.current, intent.started)
      }
      await fetchApi(apiEndpoints.auth.logout, "failed to logout", {
        method: "POST",
      })
    },
    onError: (error: Error, intent) => {
      if (intent.eligible() && location.pathname === intent.startingPath) toast.error(error.message)
    },
    onSettled: (_data, error, intent) => {
      if (!intent.eligible()) return
      if (!accountCoordinationEnabled() && logoutRejectedBeforeHandler(error)) return
      clearSessionState()
      if (location.pathname !== intent.startingPath) return
      router.replace(error && accountCoordinationEnabled() ? "/login?reconnect=1" : "/login")
      router.refresh()
    },
  })

  return {
    login: (credentials: LoginCredentials) => {
      const intent = prepareIntent()
      if (intent) loginMutation.mutate({ credentials, intent })
    },
    isLoginLoading: loginMutation.isPending,
    signup: (credentials: SignupCredentials) => {
      const intent = prepareIntent()
      if (!intent) return
      void fingerprintSignupCredentials(credentials)
        .then((credentialFingerprint) => {
          if (!intent.eligible()) return
          const attempt = selectSignupAttempt(signupAttemptRef.current, credentialFingerprint, createIdempotencyKey)
          signupAttemptRef.current = attempt
          signupMutation.mutate({ ...credentials, idempotencyKey: attempt.idempotencyKey, intent })
        })
        .catch((error: unknown) => {
          if (intent.eligible()) toast.error(error instanceof Error ? error.message : "failed to prepare signup")
        })
    },
    isSignupLoading: signupMutation.isPending,
    logout: () => {
      if (!accountIsCurrent(account)) return
      const intent = prepareIntent(true)
      if (intent) logoutMutation.mutate({ ...intent, startingPath: location.pathname })
    },
    isLogoutLoading: logoutMutation.isPending,
  }
}
