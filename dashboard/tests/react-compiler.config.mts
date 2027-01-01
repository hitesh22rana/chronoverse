import { createRequire } from "node:module"
import { defineConfig, mergeConfig } from "vitest/config"
import config from "../vitest.config"

const require = createRequire(import.meta.url)
const { transformSync } = require("next/dist/compiled/babel/core")
const reactCompiler = require("babel-plugin-react-compiler")

export default mergeConfig(config, defineConfig({
    test: {
        include: [
            "src/features/logs/logs-viewer-selection.test.tsx",
            "src/features/logs/use-job-logs-mounted.test.tsx",
            "src/features/workflows/use-workflow-details.test.tsx",
            "src/features/workflows/use-workflows.test.tsx",
            "src/features/workflows/use-schedule-preview.test.tsx",
            "src/features/jobs/use-workflow-jobs.test.tsx",
            "src/features/notifications/use-notifications.test.tsx",
            "src/features/notifications/notifications-drawer.test.tsx",
            "src/features/users/profile-drawer.test.tsx",
            "src/features/auth/use-auth.test.tsx",
            "src/features/auth/account-boundary.test.tsx",
        ],
    },
    plugins: [{
        name: "dashboard-react-compiler",
        enforce: "pre",
        transform(code, id) {
            if (!/\/src\/features\/(?:analytics|auth|jobs|logs|notifications|users|workflows)\/.*\.tsx?$/.test(id) || /\.test\.tsx?$/.test(id)) return
            return transformSync(code, {
                filename: id,
                babelrc: false,
                configFile: false,
                sourceMaps: true,
                parserOpts: { plugins: ["typescript", "jsx"] },
                plugins: [[reactCompiler, { target: "19" }]],
            })
        },
    }],
}))
