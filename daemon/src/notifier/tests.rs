use super::*;
use crate::clock::{Alarm, Deadlines};
use crate::tests::{observed, FakePower, Manual, Temp};
use serde_json::json;
use std::cell::Cell;
use tokio::time::{timeout, Instant};

#[tokio::test(flavor = "current_thread")]
async fn supervised_child_drains_diagnostics_spaces_posts_and_restarts() {
    tokio::task::LocalSet::new().run_until(async{
        let dir=Temp::new();
        let alarm=Alarm::open().unwrap();
        let log=Log::new(&dir.0,"debug").unwrap();
        let stats=crate::state::Status::new(String::new(),alarm.name,Default::default());
        let marker=dir.0.join("launches");
        let path=marker.clone();
        let notifier=Notifier::manage(|| Ok("test.pkg 10123".into()), move|_, log|{
            let mut c=Command::new("sh");c.arg("-c").arg(r#"
echo launch >> "$1"
while IFS= read -r line; do
    head -c 75000 /dev/zero | tr '\000' x >&2
    printf '\377\n' >&2
    echo 'diagnostic instead of JSON'
    case "$line" in *'"crash":true'*) exit 1;; esac
    echo '{"seq":1,"ok":true}'
done
"#).arg("mock-notifier").arg(&path);
            start_process(c,log)
        },alarm.clone(),Locks::new(Rc::new(FakePower::default()),log.clone()),stats.clone(),log);
        let scenario=async{
            let m=json!({"seq":1,"op":"post","m":{"to":"test.pkg"}});
            let before=Instant::now();
            notifier.post(m.clone()).await.unwrap();notifier.post(m.clone()).await.unwrap();
            assert!(before.elapsed()>=Duration::from_millis(198));
            assert_eq!(notifier.post(json!({"seq":3,"m":{"to":"test.pkg","crash":true}})).await,Err("temporary".into()));
            notifier.post(m).await.unwrap();
            assert_eq!(stats.borrow().notifier_restarts,1);
            assert_eq!(fs::read_to_string(&marker).unwrap().lines().count(),2);
            let text=fs::read_to_string(dir.0.join("xpushd.log")).unwrap();
            assert!(text.contains("diagnostic instead of JSON"));assert!(text.contains("xxxxx"));
        };
        tokio::select!{r=alarm.drive()=>panic!("{r:?}"),r=timeout(Duration::from_secs(5),scenario)=>r.unwrap()}
    }).await;
}
#[tokio::test(flavor = "current_thread")]
async fn spawn_backoff_has_no_work_between_deadlines() {
    tokio::task::LocalSet::new()
        .run_until(async {
            let dir = Temp::new();
            let log = Log::new(&dir.0, "debug").unwrap();
            let clock = Manual::new();
            let stats = crate::state::Status::new(String::new(), "boottime", Default::default());
            let attempts = Rc::new(Cell::new(0));
            let calls = attempts.clone();
            let n = Notifier::manage(
                || Ok("test.pkg 10123".into()),
                move |_, _| {
                    calls.set(calls.get() + 1);
                    Err(io::Error::other("missing test child"))
                },
                clock.clone(),
                Locks::new(Rc::new(FakePower::default()), log.clone()),
                stats,
                log,
            );
            let request = json!({"seq":1,"m":{"to":"test.pkg"}});
            tokio::task::yield_now().await;
            assert_eq!(attempts.get(), 0);
            assert_eq!(n.post(request.clone()).await, Err("temporary".into()));
            for (i, step) in [1000, 5000, 30000, 30000].into_iter().enumerate() {
                let at = clock.now() + step;
                let next = n.clone();
                let req = request.clone();
                let pending = tokio::task::spawn_local(async move { next.post(req).await });
                clock.set(at - 1);
                tokio::task::yield_now().await;
                assert_eq!(attempts.get(), i + 1);
                clock.set(at);
                observed(|| attempts.get() == i + 2).await;
                assert_eq!(pending.await.unwrap(), Err("temporary".into()));
            }
            clock.set(1_000_000);
            tokio::task::yield_now().await;
            assert_eq!(attempts.get(), 5);
        })
        .await;
}

#[test]
fn package_list_resolution_and_user_bounds() {
    let list = "\ncom.example.more 10420 0 /data/user/0/com.example.more\ncom.example\t10123 1 x\ncom.system 9999\ncom.invalid abc\ncom.range 100000\n";
    assert_eq!(package_uid(list, "com.example", 0), Ok(10123));
    assert_eq!(package_uid(list, "com.example", 999), Ok(99_910_123));
    assert_eq!(package_uid(list, "com.exam", 0), Err("no_package"));
    assert_eq!(package_uid(list, "com.system", 0), Err("not_allowed"));
    assert_eq!(package_uid(list, "com.system", 999), Err("not_allowed"));
    assert_eq!(package_uid(list, "com.range", 0), Err("not_allowed"));
    assert_eq!(package_uid(list, "com.invalid", 0), Err("temporary"));
    assert_eq!(
        package_uid(list, "com.example", u32::MAX),
        Err("bad_request")
    );
    for user in [json!(-1), json!("999"), json!(null), json!(1.5)] {
        assert_eq!(
            destination(&json!({"m":{"to":"test.pkg","user_id":user}})),
            Err("bad_request")
        );
    }
}

#[tokio::test(flavor = "current_thread")]
async fn pool_routes_by_user_and_evicts_least_recently_used() {
    tokio::task::LocalSet::new()
        .run_until(async {
            let dir = Temp::new();
            let alarm = Alarm::open().unwrap();
            let log = Log::new(&dir.0, "debug").unwrap();
            let stats = crate::state::Status::new(String::new(), alarm.name, Default::default());
            let packages = Rc::new(RefCell::new(String::from(
                "a.app 10001\nb.app 10002\nc.app 10003\nd.app 10004\nsystem.app 1000",
            )));
            let list = packages.clone();
            let n = Notifier::manage(
                move || Ok(list.borrow().clone()),
                |target, log| {
                    let mut cmd = Command::new("sh");
                    cmd.arg("-c")
                        .arg(
                            r#"
while IFS= read -r line; do
    case "$line" in *'"to":"'"$1"'"'*) ;; *) exit 2 ;; esac
    case "$line" in *'"user_id":'"$2"'}'*) ;; *) exit 2 ;; esac
    echo '{"ok":true,"seq":1}'
done
"#,
                        )
                        .arg("mock-target")
                        .arg(&target.pkg)
                        .arg(target.user.to_string());
                    start_process(cmd, log)
                },
                alarm.clone(),
                Locks::new(Rc::new(FakePower::default()), log.clone()),
                stats.clone(),
                log,
            );
            let post = |pkg: &str, user: u32| {
                n.post(json!({"op":"post","seq":1,"m":{"to":pkg,"user_id":user}}))
            };
            let pid = |pkg: &str, user: u32| {
                stats
                    .borrow()
                    .notifiers
                    .iter()
                    .find(|s| s.pkg == pkg && s.user == user)
                    .map(|s| s.pid)
            };
            assert_eq!(post("missing.app", 0).await, Err("no_package".into()));
            assert_eq!(post("system.app", 0).await, Err("not_allowed".into()));
            assert!(stats.borrow().notifiers.is_empty());
            post("a.app", 0).await.unwrap();
            let first = pid("a.app", 0).unwrap();
            post("a.app", 999).await.unwrap();
            let dual = pid("a.app", 999).unwrap();
            assert_ne!(dual, first);
            assert_eq!(stats.borrow().notifiers[1].uid, 99_910_001);
            post("b.app", 0).await.unwrap();
            post("c.app", 0).await.unwrap();
            post("a.app", 0).await.unwrap();
            post("d.app", 0).await.unwrap();
            assert_eq!(pid("a.app", 0), Some(first));
            assert_eq!(pid("a.app", 999), None);
            assert!(!Path::new(&format!("/proc/{dual}")).exists());
            assert_eq!(stats.borrow().notifiers.len(), 4);
            assert_eq!(stats.borrow().notifier_restarts, 0);
            let old = pid("b.app", 0).unwrap();
            let updated = packages.borrow().replace("b.app 10002", "b.app 10102");
            *packages.borrow_mut() = updated;
            post("b.app", 0).await.unwrap();
            assert_ne!(pid("b.app", 0), Some(old));
            let victim = pid("c.app", 0).unwrap();
            assert_eq!(unsafe { libc::kill(victim as i32, libc::SIGKILL) }, 0);
            observed(|| pid("c.app", 0).is_none()).await;
            assert_eq!(stats.borrow().notifier_restarts, 0);
            tokio::select! {
                r=alarm.drive()=>panic!("{r:?}"),
                r=timeout(Duration::from_secs(3),post("c.app",0))=>r.unwrap().unwrap()
            }
            assert_ne!(pid("c.app", 0), Some(victim));
            assert_eq!(stats.borrow().notifier_restarts, 1);
        })
        .await;
}

#[test]
fn dex_install_is_read_only_atomic_and_skips_unchanged_bytes() {
    use std::os::unix::fs::{symlink, MetadataExt, PermissionsExt};
    if unsafe { libc::geteuid() } != 0 {
        return;
    }
    let dir = Temp::new();
    let source = dir.0.join("notifier.dex");
    let dest = dir.0.join("public");
    fs::write(&source, b"one").unwrap();
    let handle = install_dex(&dir.0, &dest).unwrap();
    let path = classpath(&handle);
    assert_eq!(fs::metadata(&dest).unwrap().mode() & 0o777, 0o755);
    assert_eq!(fs::metadata(&path).unwrap().mode() & 0o777, 0o444);
    let inode = fs::metadata(&path).unwrap().ino();
    fs::set_permissions(&path, fs::Permissions::from_mode(0o600)).unwrap();
    install_dex(&dir.0, &dest).unwrap();
    assert_eq!(fs::metadata(&path).unwrap().ino(), inode);
    assert_eq!(fs::metadata(&path).unwrap().mode() & 0o777, 0o444);
    fs::write(&source, b"two").unwrap();
    install_dex(&dir.0, &dest).unwrap();
    assert_ne!(fs::metadata(&path).unwrap().ino(), inode);
    assert_eq!(fs::read(&path).unwrap(), b"two");
    let alias = dir.0.join("alias");
    symlink(&dest, &alias).unwrap();
    assert!(install_dex(&dir.0, &alias).is_err());
}

#[tokio::test(flavor = "current_thread")]
async fn child_reads_dex_and_icons_after_dropping_identity() {
    use std::os::unix::fs::PermissionsExt;
    if unsafe { libc::geteuid() } != 0 {
        return;
    }
    tokio::task::LocalSet::new()
        .run_until(async {
            let dir = Temp::new();
            fs::set_permissions(&dir.0, fs::Permissions::from_mode(0o700)).unwrap();
            fs::write(dir.0.join("notifier.dex"), b"dex-fixture").unwrap();
            let dex_dir = install_dex(&dir.0, &dir.0.join("public")).unwrap();
            let large = dir.0.join("large.png");
            let small = dir.0.join("small.png");
            fs::write(&large, b"large").unwrap();
            fs::write(&small, b"small").unwrap();
            let log = Log::new(&dir.0, "debug").unwrap();
            let mut cmd = Command::new("sh");
            cmd.arg("-ec")
                .arg(
                    r#"
test "$(id -u)" = 10123
test "$(id -g)" = 10123
test "$(id -G)" = 10123
test "$(cat "$CLASSPATH")" = dex-fixture
test ! -r "$1"
IFS= read -r line
for key in icon_path small_icon_path; do
    path=$(printf '%s' "$line" | sed -n "s/.*\"$key\":\"\([^\"]*\)\".*/\1/p")
    test ! -w "$path"
    case "$key" in icon_path) expected=large;; *) expected=small;; esac
    test "$(cat "$path")" = "$expected"
done
echo '{"seq":1,"ok":true}'
"#,
                )
                .arg("mock-identity")
                .arg(&large)
                .env("CLASSPATH", classpath(&dex_dir));
            app_identity(&mut cmd, 10123, &dex_dir);
            let mut p = start_process(cmd, &log).unwrap();
            let request = json!({"seq":1, "icon_path":large, "small_icon_path":small});
            assert_eq!(short(2, p.invoke(request, &log)).await.unwrap(), Ok(()));
        })
        .await;
}
