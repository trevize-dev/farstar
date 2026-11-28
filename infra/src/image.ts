/**
 * The Farstar server image, built from the repository-root Dockerfile and
 * pushed to the Fly registry of the App that runs it.
 *
 * One image is built for all three roles; the role is chosen at runtime by
 * `FARSTAR_MODES`. Each role pushes the image to its own App repository,
 * because Fly's registry is scoped to an App (`registry.fly.io/<app>`).
 * The second and third build find every layer in the builder cache.
 */
import * as Docker from '@alchemy.run/docker'
import type * as Fly from '@alchemy.run/fly'
import * as Output from 'alchemy/Output'
import * as Config from 'effect/Config'
import * as Effect from 'effect/Effect'
import { fileURLToPath } from 'node:url'

/** Repository root: the build context, and the directory of the Dockerfile. */
const REPO_ROOT = fileURLToPath(new URL('../..', import.meta.url))

const FLY_REGISTRY = 'registry.fly.io'

/** Fly Machines are x86-64. */
const MACHINE_PLATFORM = 'linux/amd64'

/**
 * In GitHub Actions, keep build layers in the Actions cache so a fresh
 * runner does not recompile from scratch. Needs a Buildx builder that can
 * export a cache (`docker/setup-buildx-action`).
 * https://alchemy.run/docker/build-caches
 */
const buildCache =
  process.env.GITHUB_ACTIONS === 'true'
    ? {
        from: ['type=gha,scope=farstar-server'],
        to: ['type=gha,scope=farstar-server,mode=max'],
      }
    : undefined

/**
 * The version the binaries report (`farstar version`, the agent's
 * `/v1/info`), from `FARSTAR_VERSION`; "dev" when unset. It is a build
 * argument, so a new value is a new image and restarts the Machines: set it
 * per release or per commit, not per run.
 */
const VERSION = process.env.FARSTAR_VERSION?.trim() || 'dev'

/**
 * Build the server image and push it to `registry.fly.io/<app>`.
 *
 * Returns the reference Machines should run: the pushed digest when the
 * registry reported one, so a Machine runs exactly the image this deploy
 * pushed and an unchanged image does not restart anything.
 */
export const serverImage = Effect.fn(function* (id: string, app: Fly.App) {
  const image = yield* Docker.Image(`${id}Image`, {
    // Fly's registry has one repository per App, named after the App. The
    // name carries the registry host: without it the push goes to Docker
    // Hub and is denied.
    name: Output.map(app.appName, (name) => `${FLY_REGISTRY}/${name}`),
    tag: 'server',
    build: {
      context: REPO_ROOT,
      platform: MACHINE_PLATFORM,
      args: { VERSION },
      ...(buildCache === undefined ? {} : { cache: buildCache }),
    },
    // Fly's registry takes any username and an API token as the password.
    // The credentials go to this build and push only; nothing runs
    // `docker login`. https://alchemy.run/docker/registries
    registry: {
      server: FLY_REGISTRY,
      username: 'x',
      password: Config.Redacted('FLY_API_TOKEN'),
    },
  })

  return Output.map(
    Output.all(image.repoDigest, image.imageRef),
    ([digest, ref]) => digest ?? ref,
  )
})
