// Every failure the user can hit ends as one short, specific sentence that says what to do. `explain` turns SDK and
// plugin errors into that; nothing else in the plugin formats errors for the user.
import { FarstarError } from 'farstar'

export type ProblemCode =
  | 'not_signed_in'
  | 'key_rejected'
  | 'boat_sign_in'
  | 'quota'
  | 'unreachable'
  | 'no_git'
  | 'no_commits'
  | 'windows'
  | 'login_unsupported'
  | 'login_expired'
  | 'provider_unsupported'
  | 'no_credential'
  | 'consent_needed'
  | 'consent_denied'
  | 'no_image'
  | 'sandbox'
  | 'not_found'
  | 'stopped'
  | 'other'

/** A failure with the sentence to show the user. */
export class Problem extends Error {
  readonly code: ProblemCode

  constructor(code: ProblemCode, message: string) {
    super(message)
    this.name = 'Problem'
    this.code = code
  }
}

export const SIGN_IN_HINT =
  'In opencode: /connect, pick Farstar, then "Sign in with boat".'

export function notSignedIn(): Problem {
  return new Problem(
    'not_signed_in',
    `You are not signed in to Farstar. ${SIGN_IN_HINT}`,
  )
}

function messageOf(error: unknown): string {
  if (error instanceof Error) return error.message
  return String(error)
}

/** Turns anything thrown into a Problem with a message for the user. */
export function explain(error: unknown, apiUrl: string): Problem {
  if (error instanceof Problem) return error
  if (error instanceof FarstarError) {
    const message = error.message
    const lower = message.toLowerCase()
    if (
      lower.includes('sign in with boat again') ||
      lower.includes('needs sign-in')
    )
      return new Problem(
        'boat_sign_in',
        `Farstar can no longer use your boat account: the boat grant was revoked or expired. Sign in with boat again (${SIGN_IN_HINT.replace('In opencode: ', '')})`,
      )
    switch (error.code) {
      case 'unauthenticated':
        return new Problem(
          'key_rejected',
          `Farstar did not accept your sign-in. Sign in again: ${SIGN_IN_HINT}`,
        )
      case 'resource_exhausted':
        return new Problem(
          'quota',
          `Your sandbox provider refused a new sandbox (quota, credit or plan limit): ${firstLine(message)}. Stop sandboxes you no longer need with /farstar stop all, or check your boat plan.`,
        )
      case 'network_error':
      case 'unavailable':
      case 'deadline_exceeded':
        return new Problem(
          'unreachable',
          `Cannot reach Farstar at ${apiUrl}: ${firstLine(message)}. Try again in a moment.`,
        )
      case 'not_found':
        return new Problem('not_found', firstLine(message))
      case 'unimplemented':
        return new Problem('unreachable', `${apiUrl} does not answer like a Farstar server. Check the plugin option "apiUrl" (or FARSTAR_API_URL).`)
      case 'failed_precondition':
        if (lower.includes('no connection') || lower.includes('no placement'))
          return new Problem(
            'quota',
            `Farstar has no sandbox provider to use: ${firstLine(message)}.`,
          )
        return new Problem('sandbox', firstLine(message))
      case 'invalid_argument':
        if (lower.includes('image'))
          return new Problem(
            'no_image',
            `The sandbox provider needs an image: ${firstLine(message)}. Set the plugin option "image" (for Docker, for example "buildpack-deps:stable-scm").`,
          )
        return new Problem('sandbox', firstLine(message))
      default:
        return new Problem('sandbox', firstLine(message))
    }
  }
  const message = messageOf(error)
  if (/ECONNREFUSED|ENOTFOUND|fetch failed|Unable to connect/i.test(message))
    return new Problem(
      'unreachable',
      `Cannot reach Farstar at ${apiUrl}. Check your network and try again.`,
    )
  return new Problem('other', firstLine(message))
}

function firstLine(text: string): string {
  const line = text.split('\n')[0] ?? ''
  return line.length > 300 ? `${line.slice(0, 297)}...` : line
}
