import LoginPage from "@/features/auth/login-page"

export default async function Page({ searchParams }: {
    searchParams: Promise<Record<string, string | string[] | undefined>>
}) {
    const params = await searchParams
    return <LoginPage reconnect={params.reconnect === "1" && Object.keys(params).length === 1} />
}
