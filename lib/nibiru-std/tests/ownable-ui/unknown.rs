use nibiru_std::ownable::PermPolicy;

#[derive(PermPolicy)]
enum Msg {
    #[perms(all_of("sai_oper"))]
    Unknown,
}

fn main() {}
