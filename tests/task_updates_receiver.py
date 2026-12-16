"""Exercise the actual Linux notify-send transport without a display or real bus.
Usage: /usr/bin/python3 tests/task_updates_receiver.py /path/to/fixture-built-quartermaster
Requires dbus-run-session, notify-send, PyGObject. Never uses the login session.
"""
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile


# No service directories / activation, no inherited session, destinations or config.
def isolated(binary):
    with tempfile.TemporaryDirectory() as tmp:
        root = Path(tmp)
        cfg = root / 'config'
        cfg.mkdir()
        (cfg / 'config.toml').write_text(f'repo = "{tmp}"\n[desktop]\nenabled = false\n[notify]\nprivate_desktop = true\n')
        conf = root / 'bus.conf'
        conf.write_text(f'''<busconfig><type>session</type><listen>unix:path={tmp}/fixture-bus</listen>
<policy context="default"><allow own="*"/><allow send_destination="*"/><allow receive_sender="*"/></policy></busconfig>''')
        env = dict(PATH='/usr/bin:/bin', HOME=tmp, XDG_RUNTIME_DIR=tmp, QUARTERMASTER_CONFIG_DIR=str(cfg), QUARTERMASTER_STATE_DIR=str(root / 'state'))
        subprocess.run(['dbus-run-session', '--config-file=' + str(conf), '--', sys.executable, '-I', __file__, '--receiver', str(binary)], env=env, check=True, timeout=20)


def receive(binary):
    # PyGObject exposes these introspection namespaces at runtime.
    from importlib import import_module
    Gio = import_module('gi.repository.Gio')
    GLib = import_module('gi.repository.GLib')
    expected = 'unix:path=' + os.environ['HOME'] + '/fixture-bus'
    assert os.environ['DBUS_SESSION_BUS_ADDRESS'].split(',')[0] == expected
    bus = Gio.bus_get_sync(Gio.BusType.SESSION, None)
    name = 'org.freedesktop.Notifications'
    owned = bus.call_sync('org.freedesktop.DBus', '/org/freedesktop/DBus', 'org.freedesktop.DBus', 'RequestName', GLib.Variant('(su)', (name, 4)), None, 0, 2000, None)
    assert owned.unpack() == (1,)
    iface = Gio.DBusNodeInfo.new_for_xml('''<node><interface name="org.freedesktop.Notifications">
<method name="GetCapabilities"><arg type="as" direction="out"/></method>
<method name="GetServerInformation"><arg type="s" direction="out"/><arg type="s" direction="out"/><arg type="s" direction="out"/><arg type="s" direction="out"/></method>
<method name="Notify"><arg type="s"/><arg type="u"/><arg type="s"/><arg type="s"/><arg type="s"/><arg type="as"/><arg type="a{sv}"/><arg type="i"/><arg type="u" direction="out"/></method>
</interface></node>''').interfaces[0]
    messages = []

    def call(_conn, _sender, _path, _iface, method, params, inv):
        if method == 'Notify':
            messages.append(params.unpack()[3:5])
            inv.return_value(GLib.Variant('(u)', (1,)))
        elif method == 'GetCapabilities':
            inv.return_value(GLib.Variant('(as)', (['body'],)))
        else:
            inv.return_value(GLib.Variant('(ssss)', ('fixture', 'fixture', '1', '1.2')))

    bus.register_object('/org/freedesktop/Notifications', iface, call)
    proc = subprocess.Popen([binary, 'notify', 'test', '--sink', 'desk-private-attention', '--json'], stdout=subprocess.PIPE)
    loop = GLib.MainLoop()

    def done():
        if proc.poll() is not None:
            loop.quit()
            return False
        return True

    GLib.timeout_add(50, done)
    loop.run()
    assert proc.returncode == 0
    assert proc.stdout is not None
    assert json.load(proc.stdout)['results'][0]['state'] == 'submitted'
    assert messages == [('Quartermaster Desk', 'Test notice. No action needed.')], messages
    print('One generic notice received over the isolated D-Bus. Physical display not tested.')


if __name__ == '__main__':
    if len(sys.argv) == 3 and sys.argv[1] == '--receiver':
        receive(sys.argv[2])
    else:
        isolated(Path(sys.argv[1]).resolve(strict=True))
