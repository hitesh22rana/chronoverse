"use client"

import { useRef } from "react"
import { useRouter } from "next/navigation"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"

import { createIdempotencyKey, fetchApi } from "@/lib/api/client"
import { apiEndpoints } from "@/lib/api/endpoints"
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

type SignupCommand = SignupCredentials & { idempotencyKey: string }

function logoutRejectedBeforeHandler(error: Error | null) {
  const status = (error as (Error & { status?: number }) | null)?.status
  // CSRF middleware and ingress can reject before logout expires the cookies.
  return status === 400 || status === 403 || status === 429
}

export function useAuth() {
  const router = useRouter()
  const queryClient = useQueryClient()
  const signupAttemptRef = useRef<SignupAttempt | null>(null)

  function clearSessionState() {
    notificationStore(queryClient).reset()
    resetWorkflowSession(queryClient)
    queryClient.clear()
  }

  const loginMutation = useMutation({
    mutationFn: async (credentials: LoginCredentials) => {
      await fetchApi(apiEndpoints.auth.login, "failed to login", {
        method: "POST",
        body: JSON.stringify({ email: credentials.email, password: credentials.password }),
      })
    },
    onSuccess: () => {
      clearSessionState()
      router.push("/")
    },
    onError: (error: Error) => {
      toast.error(error.message)
    },
  })

  const signupMutation = useMutation({
    mutationFn: async (command: SignupCommand) => {
      await fetchApi(apiEndpoints.auth.signup, "failed to signup", {
        method: "POST",
        headers: { "Idempotency-Key": command.idempotencyKey },
        body: JSON.stringify({ email: command.email, password: command.password }),
      })
    },
    onSuccess: (_, command) => {
      if (signupAttemptRef.current?.idempotencyKey === command.idempotencyKey) {
        signupAttemptRef.current = null
      }
      clearSessionState()
      router.push("/")
    },
    onError: (error: Error) => {
      toast.error(error.message)
    },
  })

  const logoutMutation = useMutation({
    mutationFn: async () => {
      await fetchApi(apiEndpoints.auth.logout, "failed to logout", {
        method: "POST",
      })
    },
    onError: (error: Error) => {
      toast.error(error.message)
    },
    onSettled: (_data, error) => {
      if (logoutRejectedBeforeHandler(error)) return
      clearSessionState()
      router.replace("/login")
      router.refresh()
    },
  })

  return {
    login: loginMutation.mutate,
    isLoginLoading: loginMutation.isPending,
    signup: (credentials: SignupCredentials) => {
      void fingerprintSignupCredentials(credentials)
        .then((credentialFingerprint) => {
          const attempt = selectSignupAttempt(signupAttemptRef.current, credentialFingerprint, createIdempotencyKey)
          signupAttemptRef.current = attempt
          signupMutation.mutate({ ...credentials, idempotencyKey: attempt.idempotencyKey })
        })
        .catch((error: unknown) => {
          toast.error(error instanceof Error ? error.message : "failed to prepare signup")
        })
    },
    isSignupLoading: signupMutation.isPending,
    logout: logoutMutation.mutate,
    isLogoutLoading: logoutMutation.isPending,
  }
}
