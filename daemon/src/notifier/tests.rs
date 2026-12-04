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
        let notifier=Notifier::manage(move|log|{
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
            let m=json!({"seq":1,"op":"post","m":{"to":"pkg"}});
            let before=Instant::now();
            notifier.post(m.clone()).await.unwrap();notifier.post(m.clone()).await.unwrap();
            assert!(before.elapsed()>=Duration::from_millis(198));
            assert_eq!(notifier.post(json!({"seq":3,"m":{"to":"other","crash":true}})).await,Err("temporary".into()));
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
            let _n = Notifier::manage(
                move |_| {
                    calls.set(calls.get() + 1);
                    Err(io::Error::other("missing test child"))
                },
                clock.clone(),
                Locks::new(Rc::new(FakePower::default()), log.clone()),
                stats,
                log,
            );
            observed(|| attempts.get() == 1).await;
            for (i, step) in [1000, 5000, 30000, 30000].into_iter().enumerate() {
                let at = clock.now() + step;
                clock.set(at - 1);
                tokio::task::yield_now().await;
                assert_eq!(attempts.get(), i + 1);
                clock.set(at);
                observed(|| attempts.get() == i + 2).await;
            }
        })
        .await;
}
