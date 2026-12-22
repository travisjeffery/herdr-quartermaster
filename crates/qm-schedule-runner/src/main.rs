//! Timer-driven schedule runner: systemd timers fire schedules, this
//! binary is what they invoke. It replaces the Go ticker's firing
//! role (the ticker is not carried over).

fn main() {
    println!("qm-schedule-runner: skeleton only — see docs/rust-reimplementation-plan.md");
}
