// Package desktop runs a streamable desktop inside a sandbox.
//
// A Manager starts and supervises the display stack: Xvfb on a free display,
// an optional window manager, and voxl (https://github.com/tembo/voxl), which
// captures the X11 display and streams it as H.264 over one WebSocket.
//
// voxl is a separate program that the agent launches. Its binary links x264
// and is therefore distributed under the GPL-2.0; Farstar is Apache-2.0 and
// neither links, vendors nor bundles it. The sandbox image has to provide
// voxl and Xvfb, and the Manager reports clearly when it does not.
//
// voxl listens on the loopback interface only and asks for a password that
// the Manager generates and keeps in memory. That password is not the
// security boundary: the relay's token check is. It only makes sure that the
// stream is reachable through the agent, which adds the password when it
// proxies a request, and never from another route into the sandbox.
package desktop
